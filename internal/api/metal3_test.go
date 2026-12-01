package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	incusapi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/require"

	"github.com/FuturFusion/incus-redfish-proxy/internal/api"
	"github.com/FuturFusion/incus-redfish-proxy/internal/api/mock"
	"github.com/FuturFusion/incus-redfish-proxy/internal/profile"
)

// Send captured Ironic and sushy request bodies directly to preserve their encoding.
const (
	metal3BootMode       = `{"Boot": {"BootSourceOverrideMode": "UEFI"}}`
	metal3CdOnce         = `{"Boot": {"BootSourceOverrideTarget": "Cd", "BootSourceOverrideEnabled": "Once"}}`
	metal3CdContinuous   = `{"Boot": {"BootSourceOverrideTarget": "Cd", "BootSourceOverrideEnabled": "Continuous"}}`
	metal3CdOnlyTarget   = `{"Boot": {"BootSourceOverrideTarget": "Cd"}}`
	metal3HddContinuous  = `{"Boot": {"BootSourceOverrideTarget": "Hdd", "BootSourceOverrideEnabled": "Continuous"}}`
	metal3HddOnce        = `{"Boot": {"BootSourceOverrideTarget": "Hdd", "BootSourceOverrideEnabled": "Once"}}`
	metal3HddOnlyTarget  = `{"Boot": {"BootSourceOverrideTarget": "Hdd"}}`
	metal3PowerOn        = `{"ResetType": "On"}`
	metal3PowerOff       = `{"ResetType": "ForceOff"}`
	metal3EjectEmptyBody = ""
)

type metal3Link struct {
	ID string `json:"@odata.id"`
}

type metal3System struct {
	PowerState string
	Links      struct {
		ManagedBy []metal3Link
	}
	VirtualMedia *metal3Link
	Boot         struct {
		Mode          *string  `json:"BootSourceOverrideMode"`
		Enabled       string   `json:"BootSourceOverrideEnabled"`
		EnabledValues []string `json:"BootSourceOverrideEnabled@Redfish.AllowableValues"`
		Target        string   `json:"BootSourceOverrideTarget"`
		TargetValues  []string `json:"BootSourceOverrideTarget@Redfish.AllowableValues"`
	}
	Actions struct {
		Reset struct {
			Target          string   `json:"target"`
			AllowableValues []string `json:"ResetType@Redfish.AllowableValues"`
		} `json:"#ComputerSystem.Reset"`
	}
}

type metal3Media struct {
	MediaTypes []string
	Inserted   bool
	Image      string
	Actions    struct {
		Insert struct {
			Target string `json:"target"`
		} `json:"#VirtualMedia.InsertMedia"`
		Eject struct {
			Target string `json:"target"`
		} `json:"#VirtualMedia.EjectMedia"`
	}
}

type metal3Client struct {
	server *httptest.Server
}

func newMetal3Client(t *testing.T, incusClient *mock.IncusClientMock) metal3Client {
	t.Helper()

	incusClient.GetServerFunc = func() (*incusapi.Server, string, error) {
		return &incusapi.Server{}, "", nil
	}

	p, err := profile.Load("metal3")
	require.NoError(t, err, "load the embedded profile")

	server := httptest.NewServer(api.NewHandler("test-instance", incusClient, api.WithProfile(p)))
	t.Cleanup(server.Close)

	return metal3Client{server: server}
}

func (c metal3Client) send(t *testing.T, method string, path string, header http.Header, body string) (int, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, c.server.URL+path, strings.NewReader(body))
	require.NoError(t, err, "build the request %s %s", method, path)
	req.Header = header.Clone()

	resp, err := c.server.Client().Do(req)
	require.NoError(t, err, "send the request %s %s", method, path)

	defer resp.Body.Close()

	answer, err := io.ReadAll(resp.Body)
	require.NoError(t, err, "read the answer to %s %s", method, path)

	return resp.StatusCode, answer
}

func (c metal3Client) get(t *testing.T, path string, resource any) {
	t.Helper()

	status, answer := c.send(t, http.MethodGet, path, http.Header{"OData-Version": {"4.0"}}, "")
	require.Equal(t, http.StatusOK, status, "read %s, the answer is %s", path, answer)

	err := json.Unmarshal(answer, resource)
	require.NoError(t, err, "decode %s, the answer is %s", path, answer)
}

func (c metal3Client) system(t *testing.T) metal3System {
	t.Helper()

	// The BareMetalHost address contains this path. The clients follow links to the media and action paths.
	var system metal3System
	c.get(t, systemPath, &system)

	return system
}

func (c metal3Client) media(t *testing.T) metal3Media {
	t.Helper()

	system := c.system(t)
	require.Len(t, system.Links.ManagedBy, 1, "the system links to its manager")

	var manager struct{ VirtualMedia metal3Link }
	c.get(t, system.Links.ManagedBy[0].ID, &manager)
	require.NotEmpty(t, manager.VirtualMedia.ID, "the manager links to the virtual media")

	var collection struct{ Members []metal3Link }
	c.get(t, manager.VirtualMedia.ID, &collection)
	require.Len(t, collection.Members, 1, "the manager has one virtual media device")

	var media metal3Media
	c.get(t, collection.Members[0].ID, &media)

	return media
}

type metal3State struct {
	// Redfish.
	power    string
	enabled  string
	target   string
	inserted bool
	image    string

	// Incus.
	status       string
	storedTarget string
	storedOnce   bool
	devices      incusapi.DevicesMap
	root         map[string]string
}

func (c metal3Client) state(t *testing.T, incusClient *mock.IncusClientMock) metal3State {
	t.Helper()

	system := c.system(t)
	media := c.media(t)

	instance, _, err := incusClient.GetInstance("test-instance")
	require.NoError(t, err, "read the instance")

	_, once := instance.Config["user.redfish.boot.once"]

	return metal3State{
		power:    system.PowerState,
		enabled:  system.Boot.Enabled,
		target:   system.Boot.Target,
		inserted: media.Inserted,
		image:    media.Image,

		status:       instance.Status,
		storedTarget: instance.Config["user.redfish.boot.target"],
		storedOnce:   once,
		devices:      instance.Devices,
		root:         instance.ExpandedDevices["root"],
	}
}

func TestMetal3_Discovery(t *testing.T) {
	t.Parallel()

	// Setup
	client := newMetal3Client(t, fakeIncus(incusapi.Instance{Status: "Stopped"}))

	// Run test
	system := client.system(t)
	media := client.media(t)

	// Maps keep the exact case of the keys. Structs ignore it.
	var exact struct {
		Boot    map[string]json.RawMessage
		Actions map[string]map[string]json.RawMessage
	}

	client.get(t, systemPath, &exact)

	// Assert
	require.Contains(t, exact.Boot, "BootSourceOverrideEnabled", "sushy needs the exact name")
	require.Contains(t, exact.Boot, "BootSourceOverrideTarget", "sushy needs the exact name")
	require.Contains(t, exact.Boot, "BootSourceOverrideTarget@Redfish.AllowableValues", "sushy needs the exact name")
	require.Contains(t, exact.Actions, "#ComputerSystem.Reset", "sushy needs the exact name")
	require.Contains(t, exact.Actions["#ComputerSystem.Reset"], "target", "sushy needs the exact name")
	require.Nil(t, system.Boot.Mode, "without a mode, Ironic does not reboot to change it")
	require.Nil(t, system.VirtualMedia, "Ironic would use the virtual media of the system instead of the manager")
	require.Subset(t, system.Boot.TargetValues, []string{"Cd", "Hdd"}, "sushy refuses a target that is not in this list")
	require.Subset(t, system.Boot.EnabledValues, []string{"Once", "Continuous"}, "the proxy offers one time and persistent overrides")
	require.NotEmpty(t, system.Actions.Reset.Target, "the reset action has a target")
	require.Empty(t, system.Actions.Reset.AllowableValues, "without a list, the proxy accepts On and ForceOff")
	require.Contains(t, media.MediaTypes, "CD", "Ironic looks for a CD drive")
	require.NotEmpty(t, media.Actions.Insert.Target, "the insert action has a target")
	require.NotEmpty(t, media.Actions.Eject.Target, "the eject action has a target")
}

func TestMetal3_Sequences(t *testing.T) {
	t.Parallel()

	images := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("image"))
	}))
	t.Cleanup(images.Close)

	image := images.URL + "/image.iso"
	insertBody := `{"Image": "` + image + `"}`

	jsonHeader := http.Header{"Content-Type": {"application/json"}, "OData-Version": {"4.0"}}
	ejectHeader := http.Header{"OData-Version": {"4.0"}}

	root := map[string]string{"type": "disk", "path": "/", "pool": "default"}
	media := map[string]string{"type": "disk", "pool": "default", "source": "test-instance-boot-media.iso", "user.redfish.image": image}
	bootMedia := map[string]string{"type": "disk", "pool": "default", "source": "test-instance-boot-media.iso", "user.redfish.image": image, "boot.priority": "10"}
	bootFirstNIC := map[string]string{"type": "nic", "boot.priority": "10"}

	system := func(t *testing.T, client metal3Client) string { t.Helper(); return systemPath }
	reset := func(t *testing.T, client metal3Client) string {
		t.Helper()
		return client.system(t).Actions.Reset.Target
	}
	insert := func(t *testing.T, client metal3Client) string {
		t.Helper()
		return client.media(t).Actions.Insert.Target
	}
	eject := func(t *testing.T, client metal3Client) string {
		t.Helper()
		return client.media(t).Actions.Eject.Target
	}

	empty := metal3State{power: "Off", enabled: "Disabled", target: "None", status: "Stopped", devices: incusapi.DevicesMap{}, root: root}
	inserted := metal3State{power: "Off", enabled: "Disabled", target: "None", inserted: true, image: image, status: "Stopped", devices: incusapi.DevicesMap{"boot-media": media}, root: root}
	cdContinuous := metal3State{power: "Off", enabled: "Continuous", target: "Cd", inserted: true, image: image, status: "Stopped", devices: incusapi.DevicesMap{"boot-media": bootMedia}, root: root}
	cdOnce := cdContinuous
	cdOnce.enabled = "Once"
	cdOnce.storedOnce = true
	hdd := metal3State{power: "Off", enabled: "Continuous", target: "Hdd", status: "Stopped", storedTarget: "Hdd", devices: incusapi.DevicesMap{}, root: root}
	hddInserted := metal3State{power: "Off", enabled: "Continuous", target: "Hdd", inserted: true, image: image, status: "Stopped", storedTarget: "Hdd", devices: incusapi.DevicesMap{"boot-media": media}, root: root}
	nicFirst := metal3State{power: "Off", enabled: "Disabled", target: "None", status: "Stopped", devices: incusapi.DevicesMap{"eth0": bootFirstNIC}, root: root}

	poweredOn := func(state metal3State) metal3State {
		state.power = "On"
		state.status = "Running"

		return state
	}

	type step struct {
		name   string
		method string
		path   func(t *testing.T, client metal3Client) string
		header http.Header
		body   string

		wantStatus  int
		wantAnswer  string
		wantUpdates int
		want        metal3State
	}

	tests := []struct {
		name    string
		config  map[string]string
		devices incusapi.DevicesMap

		wantBefore metal3State
		steps      []step
	}{
		{
			name:       "disk install",
			devices:    incusapi.DevicesMap{},
			wantBefore: empty,
			steps: []step{
				{name: "insert the ISO", method: http.MethodPost, path: insert, header: jsonHeader, body: insertBody, wantStatus: http.StatusNoContent, wantUpdates: 1, want: inserted},
				{name: "set the boot mode, which changes nothing", method: http.MethodPatch, path: system, header: jsonHeader, body: metal3BootMode, wantStatus: http.StatusNoContent, wantUpdates: 0, want: inserted},
				{name: "boot once from the CD", method: http.MethodPatch, path: system, header: jsonHeader, body: metal3CdOnce, wantStatus: http.StatusNoContent, wantUpdates: 1, want: cdOnce},
				{name: "power on, which drops the one time override", method: http.MethodPost, path: reset, header: jsonHeader, body: metal3PowerOn, wantStatus: http.StatusNoContent, wantUpdates: 1, want: poweredOn(inserted)},
				{name: "power off", method: http.MethodPost, path: reset, header: jsonHeader, body: metal3PowerOff, wantStatus: http.StatusNoContent, wantUpdates: 0, want: inserted},
				{name: "eject the ISO", method: http.MethodPost, path: eject, header: ejectHeader, body: metal3EjectEmptyBody, wantStatus: http.StatusNoContent, wantUpdates: 1, want: empty},
				{name: "boot from the disk", method: http.MethodPatch, path: system, header: jsonHeader, body: metal3HddContinuous, wantStatus: http.StatusNoContent, wantUpdates: 1, want: hdd},
				{name: "power on, which keeps the override", method: http.MethodPost, path: reset, header: jsonHeader, body: metal3PowerOn, wantStatus: http.StatusNoContent, wantUpdates: 0, want: poweredOn(hdd)},
			},
		},
		{
			name:       "new disk install after a disk install",
			config:     map[string]string{"user.redfish.boot.target": "Hdd"},
			devices:    incusapi.DevicesMap{},
			wantBefore: hdd,
			steps: []step{
				{name: "insert the ISO", method: http.MethodPost, path: insert, header: jsonHeader, body: insertBody, wantStatus: http.StatusNoContent, wantUpdates: 1, want: hddInserted},
				{name: "boot once from the CD, which drops the stored target", method: http.MethodPatch, path: system, header: jsonHeader, body: metal3CdOnce, wantStatus: http.StatusNoContent, wantUpdates: 1, want: cdOnce},
				{name: "power on, which drops the one time override", method: http.MethodPost, path: reset, header: jsonHeader, body: metal3PowerOn, wantStatus: http.StatusNoContent, wantUpdates: 1, want: poweredOn(inserted)},
			},
		},
		{
			name:       "live ISO",
			devices:    incusapi.DevicesMap{},
			wantBefore: empty,
			steps: []step{
				{name: "insert the ISO", method: http.MethodPost, path: insert, header: jsonHeader, body: insertBody, wantStatus: http.StatusNoContent, wantUpdates: 1, want: inserted},
				{name: "boot from the CD", method: http.MethodPatch, path: system, header: jsonHeader, body: metal3CdContinuous, wantStatus: http.StatusNoContent, wantUpdates: 1, want: cdContinuous},
				{name: "power on, which keeps the override", method: http.MethodPost, path: reset, header: jsonHeader, body: metal3PowerOn, wantStatus: http.StatusNoContent, wantUpdates: 0, want: poweredOn(cdContinuous)},
			},
		},
		{
			name:       "live ISO after a disk install, changes only the target",
			config:     map[string]string{"user.redfish.boot.target": "Hdd"},
			devices:    incusapi.DevicesMap{},
			wantBefore: hdd,
			steps: []step{
				{name: "insert the ISO", method: http.MethodPost, path: insert, header: jsonHeader, body: insertBody, wantStatus: http.StatusNoContent, wantUpdates: 1, want: hddInserted},
				{name: "boot from the CD", method: http.MethodPatch, path: system, header: jsonHeader, body: metal3CdOnlyTarget, wantStatus: http.StatusNoContent, wantUpdates: 1, want: cdContinuous},
			},
		},
		{
			name:       "disk boot after a live ISO, changes only the target",
			devices:    incusapi.DevicesMap{"boot-media": bootMedia},
			wantBefore: cdContinuous,
			steps: []step{
				{name: "boot from the disk", method: http.MethodPatch, path: system, header: jsonHeader, body: metal3HddOnlyTarget, wantStatus: http.StatusNoContent, wantUpdates: 1, want: hddInserted},
			},
		},
		{
			name:       "cleanup of inserted media",
			devices:    incusapi.DevicesMap{"boot-media": media},
			wantBefore: inserted,
			steps: []step{
				{name: "eject the ISO", method: http.MethodPost, path: eject, header: ejectHeader, body: metal3EjectEmptyBody, wantStatus: http.StatusNoContent, wantUpdates: 1, want: empty},
			},
		},
		{
			name:       "error - a network interface boots before the disk",
			devices:    incusapi.DevicesMap{"eth0": bootFirstNIC},
			wantBefore: nicFirst,
			steps: []step{
				{name: "boot from the disk", method: http.MethodPatch, path: system, header: jsonHeader, body: metal3HddContinuous, wantStatus: http.StatusConflict, wantAnswer: "could boot before the root disk", wantUpdates: 0, want: nicFirst},
				{name: "boot once from the disk, the fallback of Ironic", method: http.MethodPatch, path: system, header: jsonHeader, body: metal3HddOnce, wantStatus: http.StatusConflict, wantAnswer: "could boot before the root disk", wantUpdates: 0, want: nicFirst},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			incusClient := fakeIncus(incusapi.Instance{
				Status:          "Stopped",
				ExpandedDevices: incusapi.DevicesMap{"root": root},
				InstancePut:     incusapi.InstancePut{Config: tc.config, Devices: tc.devices},
			})
			client := newMetal3Client(t, incusClient)
			require.Equal(t, tc.wantBefore, client.state(t, incusClient), "the state before the sequence")

			for _, step := range tc.steps {
				path := step.path(t, client)
				updates := len(incusClient.UpdateInstanceCalls())

				// Run test
				status, answer := client.send(t, step.method, path, step.header, step.body)

				// Assert
				require.Equal(t, step.wantStatus, status, "%s: the status, the answer is %s", step.name, answer)
				require.Contains(t, string(answer), step.wantAnswer, "%s: the reason in the answer", step.name)
				require.Len(t, incusClient.UpdateInstanceCalls(), updates+step.wantUpdates, "%s: updates of the instance", step.name)
				require.Equal(t, step.want, client.state(t, incusClient), "%s: the state of Redfish and Incus", step.name)
			}
		})
	}
}
