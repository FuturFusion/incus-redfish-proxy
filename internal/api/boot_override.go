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
	return s.updateInstance(func(instance *incusapi.Instance, put *incusapi.InstancePut) (bool, error) {
		if s.bootOverride(instance).enabled == override.enabled {
			return false, nil
		}

		device, inserted := put.Devices[bootMediaDeviceName]
		if !inserted {
			return false, statusErrorf(http.StatusConflict, "no virtual media is inserted")
		}

		if put.Config == nil {
			put.Config = map[string]string{}
		}

		device = cloneStringMap(device)
		delete(device, bootPriorityKey)
		delete(put.Config, bootOnceKey)

		switch override.enabled {
		case ComputerSystemV1290BootSourceOverrideEnabledOnce:
			device[bootPriorityKey] = mediaBootPriority
			put.Config[bootOnceKey] = s.now().UTC().Format(time.RFC3339Nano)

		case ComputerSystemV1290BootSourceOverrideEnabledContinuous:
			device[bootPriorityKey] = mediaBootPriority
		}

		put.Devices[bootMediaDeviceName] = device

		return true, nil
	})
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
