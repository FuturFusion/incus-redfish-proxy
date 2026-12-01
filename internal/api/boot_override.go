package api

import (
	"net/http"
	"time"

	incusapi "github.com/lxc/incus/v7/shared/api"
)

const bootOnceKey = redfishConfigPrefix + "boot.once"

const (
	bootPriorityKey   = "boot.priority"
	mediaBootPriority = "10"
)

type bootOverride struct {
	enabled ComputerSystemV1290BootSourceOverrideEnabled
	target  ComputerSystemBootSource
}

var noBootOverride = bootOverride{enabled: ComputerSystemV1290BootSourceOverrideEnabledDisabled, target: ComputerSystemBootSourceNone}

func (s redfishServer) bootOverride(instance *incusapi.Instance) bootOverride {
	device := instance.Devices[bootMediaDeviceName]
	if device[bootPriorityKey] == "" {
		return noBootOverride
	}

	override := bootOverride{
		enabled: ComputerSystemV1290BootSourceOverrideEnabledContinuous,
		target:  bootSourceOfMedia(deviceMediaType(device)),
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
		var priority, once string

		switch {
		case override == noBootOverride:

		case !inserted:
			return false, statusErrorf(http.StatusConflict, "no virtual media is inserted")

		case unchanged:
			priority = device[bootPriorityKey]

		default:
			priority = mediaBootPriority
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

		onceChanged := setOrDelete(put.Config, bootOnceKey, once)

		if !inserted {
			return onceChanged, nil
		}

		device = cloneStringMap(device)
		priorityChanged := setOrDelete(device, bootPriorityKey, priority)
		put.Devices[bootMediaDeviceName] = device

		return onceChanged || priorityChanged, nil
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

		device, inserted := put.Devices[bootMediaDeviceName]
		if inserted {
			device = cloneStringMap(device)
			delete(device, bootPriorityKey)
			put.Devices[bootMediaDeviceName] = device
		}

		return true, nil
	})
}
