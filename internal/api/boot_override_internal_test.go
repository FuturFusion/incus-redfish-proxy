package api

import (
	"maps"
	"testing"
	"time"

	incusapi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/require"

	"github.com/FuturFusion/incus-redfish-proxy/internal/profile"
)

const (
	testBootOnce      = "2026-11-30T10:00:00Z"
	testBootOnceLater = "2026-11-30T11:00:00Z"
)

func override(enabled ComputerSystemV1290BootSourceOverrideEnabled, target ComputerSystemBootSource) bootOverride {
	return bootOverride{enabled: enabled, target: target}
}

func onceProfile() profile.Profile {
	p := profile.Default()
	p.VirtualMedia.BootOverrideOnce = true

	return p
}

func TestRedfishServer_setBootOverride(t *testing.T) {
	t.Parallel()

	const (
		disabled   = ComputerSystemV1290BootSourceOverrideEnabledDisabled
		once       = ComputerSystemV1290BootSourceOverrideEnabledOnce
		continuous = ComputerSystemV1290BootSourceOverrideEnabledContinuous

		none = ComputerSystemBootSourceNone
		cd   = ComputerSystemBootSourceCd
	)

	media := func() map[string]string { return map[string]string{"type": "disk"} }
	bootMedia := func() map[string]string { return map[string]string{"type": "disk", "boot.priority": "10"} }
	tests := []struct {
		name     string
		config   incusapi.ConfigMap
		media    map[string]string
		override bootOverride

		assertErr    require.ErrorAssertionFunc
		wantConfig   incusapi.ConfigMap
		wantMedia    map[string]string
		wantUpdates  int
		wantOverride bootOverride
	}{
		{
			name:         "repeated Cd keeps the priority of the user",
			media:        map[string]string{"type": "disk", "boot.priority": "20"},
			override:     override(continuous, cd),
			assertErr:    require.NoError,
			wantConfig:   nil,
			wantMedia:    map[string]string{"type": "disk", "boot.priority": "20"},
			wantUpdates:  0,
			wantOverride: override(continuous, cd),
		},
		{
			name:         "old marker after an eject, then disabled",
			config:       incusapi.ConfigMap{bootOnceKey: testBootOnce},
			override:     override(disabled, none),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{},
			wantUpdates:  1,
			wantOverride: override(disabled, none),
		},
		{
			name:         "old marker after an eject and an insert, then Cd continuous",
			config:       incusapi.ConfigMap{bootOnceKey: testBootOnce},
			media:        media(),
			override:     override(continuous, cd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{},
			wantMedia:    bootMedia(),
			wantUpdates:  1,
			wantOverride: override(continuous, cd),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			devices := incusapi.DevicesMap{"root": {"type": "disk", "path": "/"}, "boot-media": tc.media}
			maps.DeleteFunc(devices, func(_ string, device map[string]string) bool { return device == nil })

			updates := 0
			client := &stateClient{
				instance:  incusapi.Instance{Status: "Stopped", InstancePut: incusapi.InstancePut{Config: tc.config, Devices: devices}},
				updateErr: func(*incusapi.Instance) error { updates++; return nil },
			}
			now, err := time.Parse(time.RFC3339Nano, testBootOnceLater)
			require.NoError(t, err, "parse the time of the test")

			server := NewRedfishServer("test-instance", client, WithProfile(onceProfile()), WithClock(func() time.Time { return now }))

			// Run test
			err = server.setBootOverride(tc.override)

			// Assert
			tc.assertErr(t, err, "set the boot override")
			require.Equal(t, tc.wantUpdates, updates, "updates of the instance")
			require.Equal(t, tc.wantOverride, server.bootOverride(&client.instance), "the shown override")
			require.Equal(t, tc.wantConfig, client.instance.Config, "the stored state")
			require.Equal(t, tc.wantMedia, client.instance.Devices["boot-media"], "the virtual media")
			require.Equal(t, map[string]string{"type": "disk", "path": "/"}, client.instance.Devices["root"], "the root disk never changes")
		})
	}
}
