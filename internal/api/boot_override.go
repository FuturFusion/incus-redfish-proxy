package api

import (
	"net/http"
	"time"

	incusapi "github.com/lxc/incus/v7/shared/api"
)

const bootOnceKey = redfishConfigPrefix + "boot.once"

func bootOverride(instance *incusapi.Instance) ComputerSystemV1290BootSourceOverrideEnabled {
	if instance.Devices["boot-media"]["boot.priority"] == "" {
		return ComputerSystemV1290BootSourceOverrideEnabledDisabled
	}

	_, once := instance.Config[bootOnceKey]
	if once {
		return ComputerSystemV1290BootSourceOverrideEnabledOnce
	}

	return ComputerSystemV1290BootSourceOverrideEnabledContinuous
}

func (s redfishServer) setBootOverride(enabled ComputerSystemV1290BootSourceOverrideEnabled) error {
	return s.updateInstance(func(instance *incusapi.Instance, put *incusapi.InstancePut) (bool, error) {
		if bootOverride(instance) == enabled {
			return false, nil
		}

		device, inserted := put.Devices["boot-media"]
		if !inserted {
			return false, statusErrorf(http.StatusConflict, "no virtual media is inserted")
		}

		if put.Config == nil {
			put.Config = map[string]string{}
		}

		device = cloneStringMap(device)
		delete(device, "boot.priority")
		delete(put.Config, bootOnceKey)

		switch enabled {
		case ComputerSystemV1290BootSourceOverrideEnabledOnce:
			device["boot.priority"] = "10"
			put.Config[bootOnceKey] = s.now().UTC().Format(time.RFC3339Nano)

		case ComputerSystemV1290BootSourceOverrideEnabledContinuous:
			device["boot.priority"] = "10"
		}

		put.Devices["boot-media"] = device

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

		device, inserted := put.Devices["boot-media"]
		if inserted {
			device = cloneStringMap(device)
			delete(device, "boot.priority")
			put.Devices["boot-media"] = device
		}

		return true, nil
	})
}
