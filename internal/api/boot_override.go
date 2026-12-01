package api

import (
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	incusapi "github.com/lxc/incus/v7/shared/api"
)

const bootOnceKey = redfishConfigPrefix + "boot.once"

// Hdd works without media, so the instance holds its target. The priority of the media stands for the other targets.
const bootTargetKey = redfishConfigPrefix + "boot.target"

const (
	bootPriorityKey   = "boot.priority"
	mediaBootPriority = 10
)

type bootOverride struct {
	enabled ComputerSystemV1290BootSourceOverrideEnabled
	target  ComputerSystemBootSource
}

var noBootOverride = bootOverride{enabled: ComputerSystemV1290BootSourceOverrideEnabledDisabled, target: ComputerSystemBootSourceNone}

func (s redfishServer) bootOverride(instance *incusapi.Instance) bootOverride {
	override := bootOverride{enabled: ComputerSystemV1290BootSourceOverrideEnabledContinuous}
	device := instance.Devices[bootMediaDeviceName]

	switch {
	case device[bootPriorityKey] != "":
		// The priority decides the boot order, so it wins over a stored target.
		override.target = bootSourceOfMedia(deviceMediaType(device))

	case s.profile.VirtualMedia.BootOverrideHdd && instance.Config[bootTargetKey] == string(ComputerSystemBootSourceHdd):
		override.target = ComputerSystemBootSourceHdd

	default:
		return noBootOverride
	}

	_, once := instance.Config[bootOnceKey]
	if once {
		override.enabled = ComputerSystemV1290BootSourceOverrideEnabledOnce
	}

	return override
}

func (s redfishServer) setBootOverride(override bootOverride) error {
	if override.enabled == ComputerSystemV1290BootSourceOverrideEnabledDisabled {
		override = noBootOverride
	}

	return s.updateInstance(func(instance *incusapi.Instance, put *incusapi.InstancePut) (bool, error) {
		device, inserted := put.Devices[bootMediaDeviceName]
		unchanged := s.bootOverride(instance) == override

		// An empty value removes the key. This also removes what an earlier override left behind.
		var priority, target, once string

		switch {
		case override == noBootOverride:

		case override.target == ComputerSystemBootSourceHdd:
			err := checkHddBootOrder(instance)
			if err != nil {
				return false, err
			}

			target = string(ComputerSystemBootSourceHdd)

		case !inserted:
			return false, statusErrorf(http.StatusConflict, "no virtual media is inserted")

		default:
			required, err := requiredMediaPriority(instance)
			if err != nil {
				return false, err
			}

			priority = strconv.FormatUint(uint64(max(required, mediaBootPriority)), 10)

			// Keep the priority of the user if the media still boots first.
			current, err := bootPriority(bootMediaDeviceName, device)
			if unchanged && err == nil && current >= required {
				priority = device[bootPriorityKey]
			}
		}

		if override.enabled == ComputerSystemV1290BootSourceOverrideEnabledOnce {
			once = s.now().UTC().Format(time.RFC3339Nano)
			if unchanged {
				once = put.Config[bootOnceKey]
			}
		}

		if put.Config == nil {
			put.Config = map[string]string{}
		}

		targetChanged := setOrDelete(put.Config, bootTargetKey, target)
		onceChanged := setOrDelete(put.Config, bootOnceKey, once)

		if !inserted {
			return targetChanged || onceChanged, nil
		}

		device = cloneStringMap(device)
		priorityChanged := setOrDelete(device, bootPriorityKey, priority)
		put.Devices[bootMediaDeviceName] = device

		return targetChanged || onceChanged || priorityChanged, nil
	})
}

func setOrDelete(values map[string]string, key string, value string) bool {
	current, exists := values[key]

	if value == "" {
		delete(values, key)

		return exists
	}

	values[key] = value

	return current != value
}

func (s redfishServer) consumeBootOnce(poweredOn time.Time) error {
	// QEMU keeps the boot order of the running VM, but the config change makes the next guest reboot a full restart, which no longer boots the media.
	// Incus runs each event handler in its own goroutine, so a late event must not drop an override for the next power on.
	return s.updateInstance(func(instance *incusapi.Instance, put *incusapi.InstancePut) (bool, error) {
		marker, once := put.Config[bootOnceKey]
		if !once {
			return false, nil
		}

		// A marker without a valid time is older than any power on.
		setAt, err := time.Parse(time.RFC3339Nano, marker)
		if err == nil && !setAt.Before(poweredOn) {
			return false, nil
		}

		delete(put.Config, bootOnceKey)
		delete(put.Config, bootTargetKey)

		device, inserted := put.Devices[bootMediaDeviceName]
		if inserted {
			device = cloneStringMap(device)
			delete(device, bootPriorityKey)
			put.Devices[bootMediaDeviceName] = device
		}

		return true, nil
	})
}

func requiredMediaPriority(instance *incusapi.Instance) (uint32, error) {
	devices := maps.Clone(instanceDevices(instance))
	delete(devices, bootMediaDeviceName)

	priorities, err := bootPriorities(devices)
	if err != nil {
		return 0, err
	}

	var highest uint32

	for _, name := range slices.Sorted(maps.Keys(priorities)) {
		// Incus cannot parse a higher priority.
		if priorities[name] >= math.MaxInt32 {
			return 0, statusErrorf(http.StatusConflict, "the device %q with the %s %d leaves no higher priority for the virtual media", name, bootPriorityKey, priorities[name])
		}

		highest = max(highest, priorities[name])
	}

	return highest + 1, nil
}

func checkHddBootOrder(instance *incusapi.Instance) error {
	// Incus replaces a disk to change its priority, so the proxy never changes the root disk. It refuses Hdd if another device could boot first.
	devices := maps.Clone(instanceDevices(instance))

	// The override removes the priority of the inserted media.
	media, inserted := instance.Devices[bootMediaDeviceName]
	if inserted {
		media = cloneStringMap(media)
		delete(media, bootPriorityKey)
		devices[bootMediaDeviceName] = media
	}

	priorities, err := bootPriorities(devices)
	if err != nil {
		return err
	}

	names := slices.Sorted(maps.Keys(priorities))

	root := slices.IndexFunc(names, func(name string) bool { return isRootDisk(devices[name]) })
	if root < 0 {
		return statusErrorf(http.StatusConflict, "the instance has no root disk to boot from")
	}

	rootName := names[root]
	rootPriority := priorities[rootName]

	// New media has the priority 0.
	if rootPriority == 0 {
		return statusErrorf(http.StatusConflict, "the root disk %q has the %s 0, so virtual media could boot first, it needs at least 1", rootName, bootPriorityKey)
	}

	for _, name := range slices.Delete(names, root, root+1) {
		priority := priorities[name]
		if priority >= rootPriority {
			return statusErrorf(http.StatusConflict, "the device %q with the %s %d could boot before the root disk %q with the priority %d", name, bootPriorityKey, priority, rootName, rootPriority)
		}
	}

	return nil
}

func bootPriorities(devices incusapi.DevicesMap) (map[string]uint32, error) {
	priorities := make(map[string]uint32, len(devices))

	for _, name := range slices.Sorted(maps.Keys(devices)) {
		device := devices[name]
		if device["type"] != "disk" && device["type"] != "nic" {
			continue
		}

		priority, err := bootPriority(name, device)
		if err != nil {
			return nil, err
		}

		priorities[name] = priority
	}

	return priorities, nil
}

func isRootDisk(device map[string]string) bool {
	return device["type"] == "disk" && device["path"] == "/"
}

func bootPriority(name string, device map[string]string) (uint32, error) {
	// Same rules as deviceBootPriorities of the QEMU driver of Incus.
	value := device[bootPriorityKey]

	if value == "" && isRootDisk(device) {
		return 1, nil
	}

	if value == "" {
		return 0, nil
	}

	priority, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		return 0, statusErrorf(http.StatusConflict, "the device %q has the invalid %s %q", name, bootPriorityKey, value)
	}

	return uint32(priority), nil
}
