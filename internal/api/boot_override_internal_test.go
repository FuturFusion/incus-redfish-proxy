package api

import (
	"maps"
	"net/http"
	"testing"
	"time"

	incusapi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/require"

	"github.com/FuturFusion/incus-redfish-proxy/internal/profile"
	"github.com/FuturFusion/incus-redfish-proxy/internal/util/testing/boom"
)

const (
	testBootOnce      = "2026-11-30T10:00:00Z"
	testBootOnceLater = "2026-11-30T11:00:00Z"
)

func override(enabled ComputerSystemV1290BootSourceOverrideEnabled, target ComputerSystemBootSource) bootOverride {
	return bootOverride{enabled: enabled, target: target}
}

func hddProfile() profile.Profile {
	p := profile.Default()
	p.VirtualMedia.BootOverrideOnce = true
	p.VirtualMedia.BootOverrideHdd = true

	return p
}

func conflict(message string) require.ErrorAssertionFunc {
	return func(tt require.TestingT, err error, a ...any) {
		var statusErr *statusError

		require.ErrorAs(tt, err, &statusErr, a...)
		require.Equal(tt, http.StatusConflict, statusErr.status, a...)
		require.ErrorContains(tt, err, message, a...)
	}
}

func TestCheckHddBootOrder(t *testing.T) {
	t.Parallel()

	root := map[string]string{"type": "disk", "path": "/"}
	rootWith := func(priority string) map[string]string {
		return map[string]string{"type": "disk", "path": "/", "boot.priority": priority}
	}

	tests := []struct {
		name     string
		local    incusapi.DevicesMap
		expanded incusapi.DevicesMap

		assertErr require.ErrorAssertionFunc
	}{
		{
			name:      "success - local root disk",
			local:     incusapi.DevicesMap{"root": root},
			assertErr: require.NoError,
		},
		{
			name:      "success - root disk of an Incus profile",
			expanded:  incusapi.DevicesMap{"root": root, "eth0": {"type": "nic"}},
			assertErr: require.NoError,
		},
		{
			name:      "success - lower priority",
			local:     incusapi.DevicesMap{"root": rootWith("5"), "eth0": {"type": "nic", "boot.priority": "4"}},
			assertErr: require.NoError,
		},
		{
			name:      "success - other device types do not boot",
			local:     incusapi.DevicesMap{"root": root, "tpm": {"type": "tpm", "boot.priority": "10"}, "masked": {"type": "none", "boot.priority": "invalid"}},
			assertErr: require.NoError,
		},
		{
			name:      "success - priority of the inserted media",
			local:     incusapi.DevicesMap{"boot-media": {"type": "disk", "boot.priority": "10"}},
			expanded:  incusapi.DevicesMap{"root": root, "boot-media": {"type": "disk", "boot.priority": "10"}},
			assertErr: require.NoError,
		},
		{
			name:      "error - device with the name of the media in an Incus profile",
			expanded:  incusapi.DevicesMap{"root": root, "boot-media": {"type": "disk", "boot.priority": "10"}},
			assertErr: conflict(`the device "boot-media" with the boot.priority 10`),
		},
		{
			name:      "error - no root disk",
			local:     incusapi.DevicesMap{"data": {"type": "disk", "path": "/data"}},
			assertErr: conflict("no root disk"),
		},
		{
			name:      "error - root disk with priority 0 without media",
			local:     incusapi.DevicesMap{"root": rootWith("0")},
			assertErr: conflict(`the root disk "root" has the boot.priority 0`),
		},
		{
			name:      "error - root disk with priority 0 with media",
			local:     incusapi.DevicesMap{"root": rootWith("0"), "boot-media": {"type": "disk"}},
			assertErr: conflict(`the root disk "root" has the boot.priority 0`),
		},
		{
			name:      "error - network interface with the same priority",
			local:     incusapi.DevicesMap{"root": root, "eth0": {"type": "nic", "boot.priority": "1"}},
			assertErr: conflict(`the device "eth0" with the boot.priority 1 could boot before the root disk "root" with the priority 1`),
		},
		{
			name:      "error - network interface of an Incus profile with a higher priority",
			local:     incusapi.DevicesMap{"root": root},
			expanded:  incusapi.DevicesMap{"root": root, "eth0": {"type": "nic", "boot.priority": "10"}},
			assertErr: conflict(`the device "eth0" with the boot.priority 10`),
		},
		{
			name:      "error - first of several conflicts by name",
			local:     incusapi.DevicesMap{"root": root, "disk2": {"type": "disk", "boot.priority": "3"}, "disk1": {"type": "disk", "boot.priority": "2"}},
			assertErr: conflict(`the device "disk1" with the boot.priority 2`),
		},
		{
			name:      "error - invalid priority of the root disk",
			local:     incusapi.DevicesMap{"root": rootWith("first")},
			assertErr: conflict(`the device "root" has the invalid boot.priority "first"`),
		},
		{
			name:      "error - priority that Incus cannot parse",
			local:     incusapi.DevicesMap{"root": root, "eth0": {"type": "nic", "boot.priority": "4294967295"}},
			assertErr: conflict(`the device "eth0" has the invalid boot.priority "4294967295"`),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			instance := &incusapi.Instance{ExpandedDevices: tc.expanded, InstancePut: incusapi.InstancePut{Devices: tc.local}}
			local, expanded := cloneDevices(tc.local), cloneDevices(tc.expanded)

			// Run test
			err := checkHddBootOrder(instance)

			// Assert
			tc.assertErr(t, err, "the check of the boot order")
			require.Equal(t, local, instance.Devices, "the check keeps the devices")
			require.Equal(t, expanded, instance.ExpandedDevices, "the check keeps the expanded devices")
		})
	}
}

func TestRequiredMediaPriority(t *testing.T) {
	t.Parallel()

	root := map[string]string{"type": "disk", "path": "/"}
	bootMedia := map[string]string{"type": "disk", "boot.priority": "30"}

	tests := []struct {
		name     string
		local    incusapi.DevicesMap
		expanded incusapi.DevicesMap

		want uint32
	}{
		{
			name:  "default priority of the root disk",
			local: incusapi.DevicesMap{"root": root},
			want:  2,
		},
		{
			name:     "network interface of an Incus profile, without the media itself",
			local:    incusapi.DevicesMap{"boot-media": bootMedia},
			expanded: incusapi.DevicesMap{"root": root, "boot-media": bootMedia, "eth0": {"type": "nic", "boot.priority": "20"}},
			want:     21,
		},
		{
			name:  "other device types do not boot",
			local: incusapi.DevicesMap{"root": root, "tpm": {"type": "tpm", "boot.priority": "20"}},
			want:  2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			instance := &incusapi.Instance{ExpandedDevices: tc.expanded, InstancePut: incusapi.InstancePut{Devices: tc.local}}
			local, expanded := cloneDevices(tc.local), cloneDevices(tc.expanded)

			// Run test
			got, err := requiredMediaPriority(instance)

			// Assert
			require.NoError(t, err, "find the priority")
			require.Equal(t, tc.want, got, "the lowest priority that boots first")
			require.Equal(t, local, instance.Devices, "the devices stay the same")
			require.Equal(t, expanded, instance.ExpandedDevices, "the expanded devices stay the same")
		})
	}
}

func cloneDevices(devices incusapi.DevicesMap) incusapi.DevicesMap {
	cloned := maps.Clone(devices)
	for name, device := range cloned {
		cloned[name] = maps.Clone(device)
	}

	return cloned
}

func TestRedfishServer_setBootOverride(t *testing.T) {
	t.Parallel()

	const (
		disabled   = ComputerSystemV1290BootSourceOverrideEnabledDisabled
		once       = ComputerSystemV1290BootSourceOverrideEnabledOnce
		continuous = ComputerSystemV1290BootSourceOverrideEnabledContinuous

		none = ComputerSystemBootSourceNone
		cd   = ComputerSystemBootSourceCd
		usb  = ComputerSystemBootSourceUsb
		hdd  = ComputerSystemBootSourceHdd
	)

	media := func() map[string]string { return map[string]string{"type": "disk"} }
	bootMedia := func() map[string]string { return map[string]string{"type": "disk", "boot.priority": "10"} }
	usbMedia := func(values map[string]string) map[string]string {
		values[bootMediaTypeKey] = "USBStick"

		return values
	}

	tests := []struct {
		name     string
		config   incusapi.ConfigMap
		root     map[string]string
		media    map[string]string
		nic      map[string]string
		override bootOverride

		assertErr    require.ErrorAssertionFunc
		wantConfig   incusapi.ConfigMap
		wantMedia    map[string]string
		wantUpdates  int
		wantOverride bootOverride
	}{
		{
			name:         "Hdd continuous without media",
			override:     override(continuous, hdd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{bootTargetKey: "Hdd"},
			wantUpdates:  1,
			wantOverride: override(continuous, hdd),
		},
		{
			name:         "Hdd once without media",
			override:     override(once, hdd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{bootTargetKey: "Hdd", bootOnceKey: testBootOnceLater},
			wantUpdates:  1,
			wantOverride: override(once, hdd),
		},
		{
			name:         "Cd once to Hdd once, same enabled value",
			config:       incusapi.ConfigMap{bootOnceKey: testBootOnce},
			media:        bootMedia(),
			override:     override(once, hdd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{bootTargetKey: "Hdd", bootOnceKey: testBootOnceLater},
			wantMedia:    media(),
			wantUpdates:  1,
			wantOverride: override(once, hdd),
		},
		{
			name:         "Cd continuous to Hdd continuous, same enabled value",
			media:        bootMedia(),
			override:     override(continuous, hdd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{bootTargetKey: "Hdd"},
			wantMedia:    media(),
			wantUpdates:  1,
			wantOverride: override(continuous, hdd),
		},
		{
			name:         "Hdd continuous to Cd continuous, same enabled value",
			config:       incusapi.ConfigMap{bootTargetKey: "Hdd"},
			media:        media(),
			override:     override(continuous, cd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{},
			wantMedia:    bootMedia(),
			wantUpdates:  1,
			wantOverride: override(continuous, cd),
		},
		{
			name:         "Hdd once to Usb once, same enabled value",
			config:       incusapi.ConfigMap{bootTargetKey: "Hdd", bootOnceKey: testBootOnce},
			media:        usbMedia(media()),
			override:     override(once, usb),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{bootOnceKey: testBootOnceLater},
			wantMedia:    usbMedia(bootMedia()),
			wantUpdates:  1,
			wantOverride: override(once, usb),
		},
		{
			name:         "Hdd once to Hdd continuous",
			config:       incusapi.ConfigMap{bootTargetKey: "Hdd", bootOnceKey: testBootOnce},
			override:     override(continuous, hdd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{bootTargetKey: "Hdd"},
			wantUpdates:  1,
			wantOverride: override(continuous, hdd),
		},
		{
			name:         "Hdd to disabled ignores the target",
			config:       incusapi.ConfigMap{bootTargetKey: "Hdd", bootOnceKey: testBootOnce},
			override:     override(disabled, cd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{},
			wantUpdates:  1,
			wantOverride: override(disabled, none),
		},
		{
			name:         "repeated Hdd once keeps the marker",
			config:       incusapi.ConfigMap{bootTargetKey: "Hdd", bootOnceKey: testBootOnce},
			override:     override(once, hdd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{bootTargetKey: "Hdd", bootOnceKey: testBootOnce},
			wantUpdates:  0,
			wantOverride: override(once, hdd),
		},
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
			name:         "Cd boots before a root disk with a higher priority",
			config:       incusapi.ConfigMap{bootTargetKey: "Hdd"},
			root:         map[string]string{"type": "disk", "path": "/", "boot.priority": "11"},
			media:        media(),
			nic:          map[string]string{"type": "nic", "boot.priority": "10"},
			override:     override(continuous, cd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{},
			wantMedia:    map[string]string{"type": "disk", "boot.priority": "12"},
			wantUpdates:  1,
			wantOverride: override(continuous, cd),
		},
		{
			name:         "Cd boots before a network interface with the same priority",
			media:        media(),
			nic:          map[string]string{"type": "nic", "boot.priority": "10"},
			override:     override(continuous, cd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{},
			wantMedia:    map[string]string{"type": "disk", "boot.priority": "11"},
			wantUpdates:  1,
			wantOverride: override(continuous, cd),
		},
		{
			name:         "repeated Cd once raises a priority that is too low and keeps the marker",
			config:       incusapi.ConfigMap{bootOnceKey: testBootOnce},
			media:        bootMedia(),
			nic:          map[string]string{"type": "nic", "boot.priority": "20"},
			override:     override(once, cd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{bootOnceKey: testBootOnce},
			wantMedia:    map[string]string{"type": "disk", "boot.priority": "21"},
			wantUpdates:  1,
			wantOverride: override(once, cd),
		},
		{
			name:         "repeated Cd keeps a low priority of the user that boots first",
			media:        map[string]string{"type": "disk", "boot.priority": "2"},
			override:     override(continuous, cd),
			assertErr:    require.NoError,
			wantConfig:   nil,
			wantMedia:    map[string]string{"type": "disk", "boot.priority": "2"},
			wantUpdates:  0,
			wantOverride: override(continuous, cd),
		},
		{
			name:         "repeated Cd replaces a priority that Incus cannot parse",
			media:        map[string]string{"type": "disk", "boot.priority": "4294967295"},
			override:     override(continuous, cd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{},
			wantMedia:    bootMedia(),
			wantUpdates:  1,
			wantOverride: override(continuous, cd),
		},
		{
			name:         "error - no higher priority for Cd keeps Hdd",
			config:       incusapi.ConfigMap{bootTargetKey: "Hdd"},
			media:        media(),
			nic:          map[string]string{"type": "nic", "boot.priority": "2147483647"},
			override:     override(continuous, cd),
			assertErr:    conflict(`the device "eth0" with the boot.priority 2147483647 leaves no higher priority`),
			wantConfig:   incusapi.ConfigMap{bootTargetKey: "Hdd"},
			wantMedia:    media(),
			wantUpdates:  0,
			wantOverride: override(continuous, hdd),
		},
		{
			name:         "error - invalid priority of another device keeps Hdd",
			config:       incusapi.ConfigMap{bootTargetKey: "Hdd"},
			media:        media(),
			nic:          map[string]string{"type": "nic", "boot.priority": "first"},
			override:     override(continuous, cd),
			assertErr:    conflict(`the device "eth0" has the invalid boot.priority "first"`),
			wantConfig:   incusapi.ConfigMap{bootTargetKey: "Hdd"},
			wantMedia:    media(),
			wantUpdates:  0,
			wantOverride: override(continuous, hdd),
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
			name:         "old marker after an eject, then Hdd continuous",
			config:       incusapi.ConfigMap{bootOnceKey: testBootOnce},
			override:     override(continuous, hdd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{bootTargetKey: "Hdd"},
			wantUpdates:  1,
			wantOverride: override(continuous, hdd),
		},
		{
			name:         "old marker after an eject, then Hdd once",
			config:       incusapi.ConfigMap{bootOnceKey: testBootOnce},
			override:     override(once, hdd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{bootTargetKey: "Hdd", bootOnceKey: testBootOnceLater},
			wantUpdates:  1,
			wantOverride: override(once, hdd),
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
		{
			name:         "inconsistent state, then the shown override",
			config:       incusapi.ConfigMap{bootTargetKey: "Hdd"},
			media:        bootMedia(),
			override:     override(continuous, cd),
			assertErr:    require.NoError,
			wantConfig:   incusapi.ConfigMap{},
			wantMedia:    bootMedia(),
			wantUpdates:  1,
			wantOverride: override(continuous, cd),
		},
		{
			name:         "error - Cd without media keeps Hdd",
			config:       incusapi.ConfigMap{bootTargetKey: "Hdd"},
			override:     override(continuous, cd),
			assertErr:    conflict("no virtual media is inserted"),
			wantConfig:   incusapi.ConfigMap{bootTargetKey: "Hdd"},
			wantUpdates:  0,
			wantOverride: override(continuous, hdd),
		},
		{
			name:         "error - boot order conflict keeps Cd",
			config:       incusapi.ConfigMap{bootOnceKey: testBootOnce},
			media:        bootMedia(),
			nic:          map[string]string{"type": "nic", "boot.priority": "5"},
			override:     override(continuous, hdd),
			assertErr:    conflict(`the device "eth0"`),
			wantConfig:   incusapi.ConfigMap{bootOnceKey: testBootOnce},
			wantMedia:    bootMedia(),
			wantUpdates:  0,
			wantOverride: override(once, cd),
		},
		{
			name:         "error - boot order conflict of a repeated Hdd",
			config:       incusapi.ConfigMap{bootTargetKey: "Hdd"},
			nic:          map[string]string{"type": "nic", "boot.priority": "5"},
			override:     override(continuous, hdd),
			assertErr:    conflict(`the device "eth0"`),
			wantConfig:   incusapi.ConfigMap{bootTargetKey: "Hdd"},
			wantUpdates:  0,
			wantOverride: override(continuous, hdd),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			root := map[string]string{"type": "disk", "path": "/"}
			maps.Copy(root, tc.root)
			wantRoot := maps.Clone(root)

			devices := incusapi.DevicesMap{"root": root, "boot-media": tc.media, "eth0": tc.nic}
			maps.DeleteFunc(devices, func(_ string, device map[string]string) bool { return device == nil })

			updates := 0
			client := &stateClient{
				instance:  incusapi.Instance{Status: "Stopped", InstancePut: incusapi.InstancePut{Config: tc.config, Devices: devices}},
				updateErr: func(*incusapi.Instance) error { updates++; return nil },
			}
			now, err := time.Parse(time.RFC3339Nano, testBootOnceLater)
			require.NoError(t, err, "parse the time of the test")

			server := NewRedfishServer("test-instance", client, WithProfile(hddProfile()), WithClock(func() time.Time { return now }))

			// Run test
			err = server.setBootOverride(tc.override)

			// Assert
			tc.assertErr(t, err, "set the boot override")
			require.Equal(t, tc.wantUpdates, updates, "updates of the instance")
			require.Equal(t, tc.wantOverride, server.bootOverride(&client.instance), "the shown override")
			require.Equal(t, tc.wantConfig, client.instance.Config, "the stored state")
			require.Equal(t, tc.wantMedia, client.instance.Devices["boot-media"], "the virtual media")
			require.Equal(t, wantRoot, client.instance.Devices["root"], "the root disk never changes")
		})
	}
}

func TestRedfishServer_bootOverride(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		profile profile.Profile
		config  incusapi.ConfigMap
		media   map[string]string

		want bootOverride
	}{
		{
			name:    "stored Hdd",
			profile: hddProfile(),
			config:  incusapi.ConfigMap{bootTargetKey: "Hdd"},
			want:    override(ComputerSystemV1290BootSourceOverrideEnabledContinuous, ComputerSystemBootSourceHdd),
		},
		{
			name:    "stored Hdd of another profile",
			profile: profile.Default(),
			config:  incusapi.ConfigMap{bootTargetKey: "Hdd", bootOnceKey: testBootOnce},
			want:    noBootOverride,
		},
		{
			name:    "unknown stored target",
			profile: hddProfile(),
			config:  incusapi.ConfigMap{bootTargetKey: "Pxe"},
			want:    noBootOverride,
		},
		{
			name:    "priority of the media wins over Hdd",
			profile: hddProfile(),
			config:  incusapi.ConfigMap{bootTargetKey: "Hdd"},
			media:   map[string]string{"boot.priority": "10"},
			want:    override(ComputerSystemV1290BootSourceOverrideEnabledContinuous, ComputerSystemBootSourceCd),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			instance := &incusapi.Instance{InstancePut: incusapi.InstancePut{Config: tc.config, Devices: incusapi.DevicesMap{"boot-media": tc.media}}}
			server := NewRedfishServer("test-instance", nil, WithProfile(tc.profile))

			// Run test
			got := server.bootOverride(instance)

			// Assert
			require.Equal(t, tc.want, got, "the boot override")
		})
	}
}

func TestRedfishServer_setBootOverrideCleansOtherProfile(t *testing.T) {
	t.Parallel()

	// Setup
	client := &stateClient{instance: incusapi.Instance{InstancePut: incusapi.InstancePut{Config: incusapi.ConfigMap{bootTargetKey: "Hdd", "user.keep": "1"}}}}
	server := NewRedfishServer("test-instance", client)

	// Run test
	err := server.setBootOverride(noBootOverride)

	// Assert
	require.NoError(t, err, "disable the boot override")
	require.Equal(t, incusapi.ConfigMap{"user.keep": "1"}, client.instance.Config, "the PATCH removes the target the profile does not offer")
}

func TestRedfishServer_setBootOverrideUpdateErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		updateErr func(instance *incusapi.Instance) error

		assertErr   require.ErrorAssertionFunc
		wantUpdates int
	}{
		{
			name:        "failed update",
			updateErr:   func(*incusapi.Instance) error { return boom.Error },
			assertErr:   boom.ErrorIs,
			wantUpdates: 1,
		},
		{
			name: "the retry after an ETag conflict checks the boot order again",
			updateErr: func(instance *incusapi.Instance) error {
				instance.Devices = incusapi.DevicesMap{
					"root": {"type": "disk", "path": "/"}, "boot-media": {"type": "disk", "boot.priority": "10"}, "eth0": {"type": "nic", "boot.priority": "5"},
				}

				return incusapi.StatusErrorf(http.StatusPreconditionFailed, "ETag doesn't match")
			},
			assertErr:   conflict(`the device "eth0"`),
			wantUpdates: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			updates := 0
			client := &stateClient{
				instance: incusapi.Instance{InstancePut: incusapi.InstancePut{
					Config:  incusapi.ConfigMap{bootOnceKey: testBootOnce},
					Devices: incusapi.DevicesMap{"root": {"type": "disk", "path": "/"}, "boot-media": {"type": "disk", "boot.priority": "10"}},
				}},
				updateErr: func(instance *incusapi.Instance) error {
					updates++

					return tc.updateErr(instance)
				},
			}
			server := NewRedfishServer("test-instance", client, WithProfile(hddProfile()))

			// Run test
			err := server.setBootOverride(override(ComputerSystemV1290BootSourceOverrideEnabledContinuous, ComputerSystemBootSourceHdd))

			// Assert
			tc.assertErr(t, err, "set the boot override")
			require.Equal(t, tc.wantUpdates, updates, "attempted updates")
			require.Equal(t, incusapi.ConfigMap{bootOnceKey: testBootOnce}, client.instance.Config, "the stored state stays")
			require.Equal(t, map[string]string{"type": "disk", "boot.priority": "10"}, client.instance.Devices["boot-media"], "the media keeps its priority")
		})
	}
}

func TestRedfishServer_consumeBootOnceHdd(t *testing.T) {
	t.Parallel()

	setAt, err := time.Parse(time.RFC3339Nano, testBootOnce)
	require.NoError(t, err, "parse the time of the override")

	tests := []struct {
		name      string
		config    incusapi.ConfigMap
		poweredOn time.Time

		wantConfig incusapi.ConfigMap
	}{
		{
			name:       "the power on drops Hdd once",
			config:     incusapi.ConfigMap{bootTargetKey: "Hdd", bootOnceKey: testBootOnce},
			poweredOn:  setAt.Add(time.Second),
			wantConfig: incusapi.ConfigMap{},
		},
		{
			name:       "a late event keeps the target and the marker",
			config:     incusapi.ConfigMap{bootTargetKey: "Hdd", bootOnceKey: testBootOnce},
			poweredOn:  setAt.Add(-time.Second),
			wantConfig: incusapi.ConfigMap{bootTargetKey: "Hdd", bootOnceKey: testBootOnce},
		},
		{
			name:       "the power on keeps Hdd continuous",
			config:     incusapi.ConfigMap{bootTargetKey: "Hdd"},
			poweredOn:  setAt.Add(time.Second),
			wantConfig: incusapi.ConfigMap{bootTargetKey: "Hdd"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			client := &stateClient{instance: incusapi.Instance{InstancePut: incusapi.InstancePut{Config: tc.config}}}
			server := NewRedfishServer("test-instance", client, WithProfile(hddProfile()))

			// Run test
			err := server.consumeBootOnce(tc.poweredOn)

			// Assert
			require.NoError(t, err, "handle the power on")
			require.Equal(t, tc.wantConfig, client.instance.Config, "the stored state")
		})
	}
}
