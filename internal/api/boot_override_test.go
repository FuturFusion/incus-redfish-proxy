package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	incusapi "github.com/lxc/incus/v7/shared/api"
	"github.com/stmcginnis/gofish/schemas"
	"github.com/stretchr/testify/require"

	"github.com/FuturFusion/incus-redfish-proxy/internal/api"
	"github.com/FuturFusion/incus-redfish-proxy/internal/profile"
)

func hddProfile() profile.Profile {
	p := profile.Default()
	p.VirtualMedia.BootOverrideOnce = true
	p.VirtualMedia.BootOverrideHdd = true

	return p
}

func TestRedfishServer_PatchBootHdd(t *testing.T) {
	t.Parallel()

	root := map[string]string{"type": "disk", "path": "/"}
	media := map[string]string{"type": "disk"}
	bootMedia := map[string]string{"type": "disk", "boot.priority": "10"}
	storedHdd := map[string]string{"user.redfish.boot.target": "Hdd"}

	tests := []struct {
		name    string
		config  map[string]string
		devices incusapi.DevicesMap
		boot    map[string]any

		wantStatus  int
		wantEnabled schemas.BootSourceOverrideEnabled
		wantTarget  schemas.BootSource
		wantUpdates int
	}{
		{
			name:        "target and enabled value",
			devices:     incusapi.DevicesMap{"root": root},
			boot:        map[string]any{"BootSourceOverrideTarget": "Hdd", "BootSourceOverrideEnabled": "Continuous"},
			wantStatus:  http.StatusNoContent,
			wantEnabled: schemas.ContinuousBootSourceOverrideEnabled,
			wantTarget:  schemas.HddBootSource,
			wantUpdates: 1,
		},
		{
			name:        "only the target, keeps the enabled value",
			devices:     incusapi.DevicesMap{"root": root, "boot-media": bootMedia},
			boot:        map[string]any{"BootSourceOverrideTarget": "Hdd"},
			wantStatus:  http.StatusNoContent,
			wantEnabled: schemas.ContinuousBootSourceOverrideEnabled,
			wantTarget:  schemas.HddBootSource,
			wantUpdates: 1,
		},
		{
			name:        "only the target, stays disabled",
			devices:     incusapi.DevicesMap{"root": root},
			boot:        map[string]any{"BootSourceOverrideTarget": "Hdd"},
			wantStatus:  http.StatusNoContent,
			wantEnabled: schemas.DisabledBootSourceOverrideEnabled,
			wantTarget:  schemas.NoneBootSource,
			wantUpdates: 0,
		},
		{
			name:        "only the enabled value, keeps the target",
			config:      storedHdd,
			devices:     incusapi.DevicesMap{"root": root, "boot-media": media},
			boot:        map[string]any{"BootSourceOverrideEnabled": "Once"},
			wantStatus:  http.StatusNoContent,
			wantEnabled: schemas.OnceBootSourceOverrideEnabled,
			wantTarget:  schemas.HddBootSource,
			wantUpdates: 1,
		},
		{
			name:        "only the disabled value",
			config:      storedHdd,
			devices:     incusapi.DevicesMap{"root": root},
			boot:        map[string]any{"BootSourceOverrideEnabled": "Disabled"},
			wantStatus:  http.StatusNoContent,
			wantEnabled: schemas.DisabledBootSourceOverrideEnabled,
			wantTarget:  schemas.NoneBootSource,
			wantUpdates: 1,
		},
		{
			name:        "only the target None without media clears Hdd",
			config:      map[string]string{"user.redfish.boot.target": "Hdd", "user.redfish.boot.once": "2026-11-30T10:00:00Z"},
			devices:     incusapi.DevicesMap{"root": root},
			boot:        map[string]any{"BootSourceOverrideTarget": "None"},
			wantStatus:  http.StatusNoContent,
			wantEnabled: schemas.DisabledBootSourceOverrideEnabled,
			wantTarget:  schemas.NoneBootSource,
			wantUpdates: 1,
		},
		{
			name:        "only the target None with media clears Hdd",
			config:      storedHdd,
			devices:     incusapi.DevicesMap{"root": root, "boot-media": media},
			boot:        map[string]any{"BootSourceOverrideTarget": "None"},
			wantStatus:  http.StatusNoContent,
			wantEnabled: schemas.DisabledBootSourceOverrideEnabled,
			wantTarget:  schemas.NoneBootSource,
			wantUpdates: 1,
		},
		{
			name:        "only the target None clears Cd",
			devices:     incusapi.DevicesMap{"root": root, "boot-media": bootMedia},
			boot:        map[string]any{"BootSourceOverrideTarget": "None"},
			wantStatus:  http.StatusNoContent,
			wantEnabled: schemas.DisabledBootSourceOverrideEnabled,
			wantTarget:  schemas.NoneBootSource,
			wantUpdates: 1,
		},
		{
			name:        "error - enabled override with the target None keeps Hdd",
			config:      storedHdd,
			devices:     incusapi.DevicesMap{"root": root, "boot-media": media},
			boot:        map[string]any{"BootSourceOverrideTarget": "None", "BootSourceOverrideEnabled": "Continuous"},
			wantStatus:  http.StatusBadRequest,
			wantEnabled: schemas.ContinuousBootSourceOverrideEnabled,
			wantTarget:  schemas.HddBootSource,
			wantUpdates: 0,
		},
		{
			name:        "error - target of other media keeps Hdd",
			config:      storedHdd,
			devices:     incusapi.DevicesMap{"root": root, "boot-media": map[string]string{"type": "disk", "user.redfish.media_type": "USBStick"}},
			boot:        map[string]any{"BootSourceOverrideTarget": "Cd"},
			wantStatus:  http.StatusBadRequest,
			wantEnabled: schemas.ContinuousBootSourceOverrideEnabled,
			wantTarget:  schemas.HddBootSource,
			wantUpdates: 0,
		},
		{
			name:        "error - only the target with a boot order conflict",
			devices:     incusapi.DevicesMap{"root": root, "boot-media": bootMedia, "eth0": {"type": "nic", "boot.priority": "20"}},
			boot:        map[string]any{"BootSourceOverrideTarget": "Hdd"},
			wantStatus:  http.StatusConflict,
			wantEnabled: schemas.ContinuousBootSourceOverrideEnabled,
			wantTarget:  schemas.CdBootSource,
			wantUpdates: 0,
		},
		{
			name:        "error - only the enabled value with a boot order conflict",
			config:      storedHdd,
			devices:     incusapi.DevicesMap{"root": root, "eth0": {"type": "nic", "boot.priority": "20"}},
			boot:        map[string]any{"BootSourceOverrideEnabled": "Once"},
			wantStatus:  http.StatusConflict,
			wantEnabled: schemas.ContinuousBootSourceOverrideEnabled,
			wantTarget:  schemas.HddBootSource,
			wantUpdates: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			incusClient := fakeIncus(incusapi.Instance{Status: "Stopped", InstancePut: incusapi.InstancePut{Config: tc.config, Devices: tc.devices}})
			client := setup(t, incusClient, api.WithProfile(hddProfile()))

			// Run test
			resp, err := client.Patch(systemPath, map[string]any{"Boot": tc.boot})
			answer := answerOf(t, resp, err)

			// Assert
			boot := getSystem(t, client).Boot
			require.Equal(t, tc.wantStatus, answer.status, "the status of the PATCH")
			require.Equal(t, tc.wantEnabled, boot.BootSourceOverrideEnabled, "BootSourceOverrideEnabled")
			require.Equal(t, tc.wantTarget, boot.BootSourceOverrideTarget, "BootSourceOverrideTarget")
			require.Len(t, incusClient.UpdateInstanceCalls(), tc.wantUpdates, "updates of the instance")
		})
	}
}

func TestRedfishServer_BootHddWithMedia(t *testing.T) {
	t.Parallel()

	// Setup
	images := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("image"))
	}))
	t.Cleanup(images.Close)

	rootOfProfile := incusapi.DevicesMap{"root": {"type": "disk", "path": "/"}}
	incusClient := fakeIncus(incusapi.Instance{Status: "Stopped", ExpandedDevices: rootOfProfile, InstancePut: incusapi.InstancePut{Devices: incusapi.DevicesMap{}}})
	client := setup(t, incusClient, api.WithProfile(hddProfile()))

	resp, err := client.Patch(systemPath, map[string]any{"Boot": map[string]any{"BootSourceOverrideTarget": "Hdd", "BootSourceOverrideEnabled": "Once"}})
	require.Equal(t, http.StatusNoContent, answerOf(t, resp, err).status, "boot once from the root disk")

	// Run test
	resp, err = client.Post(mediaActions+"/VirtualMedia.InsertMedia", map[string]any{"Image": images.URL + "/image.iso"})
	inserted := answerOf(t, resp, err)
	afterInsert := getSystem(t, client).Boot

	resp, err = client.Post(mediaActions+"/VirtualMedia.EjectMedia", map[string]any{})
	ejected := answerOf(t, resp, err)
	afterEject := getSystem(t, client).Boot

	afterRestart := getSystem(t, setup(t, incusClient, api.WithProfile(hddProfile()))).Boot
	otherProfile := getSystem(t, setup(t, incusClient)).Boot

	// Assert
	require.Equal(t, http.StatusNoContent, inserted.status, "insert the media")
	require.Equal(t, schemas.HddBootSource, afterInsert.BootSourceOverrideTarget, "the insert keeps the target")
	require.Equal(t, schemas.OnceBootSourceOverrideEnabled, afterInsert.BootSourceOverrideEnabled, "the insert keeps the marker")
	require.Equal(t, http.StatusNoContent, ejected.status, "eject the media")
	require.Equal(t, schemas.HddBootSource, afterEject.BootSourceOverrideTarget, "the eject keeps the target")
	require.Equal(t, schemas.OnceBootSourceOverrideEnabled, afterEject.BootSourceOverrideEnabled, "the eject keeps the marker")
	require.Equal(t, afterEject.BootSourceOverrideTarget, afterRestart.BootSourceOverrideTarget, "a restart of the proxy keeps the target")
	require.Equal(t, afterEject.BootSourceOverrideEnabled, afterRestart.BootSourceOverrideEnabled, "a restart of the proxy keeps the marker")
	require.Equal(t, schemas.DisabledBootSourceOverrideEnabled, otherProfile.BootSourceOverrideEnabled, "a profile without Hdd ignores the stored target")

	for _, call := range incusClient.UpdateInstanceCalls() {
		require.NotContains(t, call.Instance.Devices, "root", "the proxy never copies or changes the root disk of the Incus profile")
	}
}
