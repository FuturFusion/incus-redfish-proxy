//go:build e2e

package e2e_test

import (
	"bytes"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/require"
)

// The copy of the Alpine image on the root disk shows another menu entry. GRUB searches its files by the label, so the copy needs its own label.
// Every replacement has the length of the original.
const (
	isoMenu   = "Linux virt"
	diskMenu  = "Linux disk"
	isoLabel  = "alpine-virt 3.24.3 x86_64"
	diskLabel = "alpine-disk 3.24.3 x86_64"
)

func offsets(data []byte, text string) []int {
	var found []int

	for from := 0; ; {
		index := bytes.Index(data[from:], []byte(text))
		if index < 0 {
			return found
		}

		found = append(found, from+index)
		from += index + len(text)
	}
}

// installDisk copies the CD to the root disk and changes the menu entry and the label of the copy.
func (c *console) installDisk(t *testing.T, prompt int, image []byte) {
	t.Helper()

	// The shell echoes the command, so the command must not contain the text to wait for.
	run := func(command string) {
		c.send(t, command+" && echo 'command '\"succeeded\"\r")
		done := c.waitFor(t, prompt, "command succeeded", 2*time.Minute)
		prompt = c.waitFor(t, done, shellPrompt, time.Minute)
	}

	run("dd if=/dev/sr0 of=/dev/sda bs=1M 2>/dev/null")

	replacements := []struct {
		old    string
		new    string
		places int
	}{
		{old: `menuentry "` + isoMenu, new: `menuentry "` + diskMenu, places: 1},
		{old: isoLabel, new: diskLabel, places: 3},
	}

	for _, replacement := range replacements {
		places := offsets(image, replacement.old)
		require.Len(t, places, replacement.places, "places of %q in the Alpine image", replacement.old)

		for _, offset := range places {
			run(fmt.Sprintf("printf '%s' | dd of=/dev/sda bs=1 seek=%d conv=notrunc 2>/dev/null", replacement.new, offset))
		}
	}

	run("sync")
}

func (p *proxy) powerOnWithConsole(t *testing.T) *console {
	t.Helper()

	resp := p.reset(t, "On")
	require.Equal(t, http.StatusNoContent, resp.status, "power on: %s", resp.body)

	return attachConsole(t, p.vm)
}

func instanceDevice(t *testing.T, vm string, name string) map[string]string {
	t.Helper()

	instance, _, err := env.client.GetInstance(vm)
	require.NoError(t, err, "read the devices of the VM %s", vm)

	return instance.Devices[name]
}

func TestBoot_Hdd(t *testing.T) {
	t.Parallel()

	// Setup
	vm := newVM(t)
	p := startProxy(t, vm, "testdata/profiles/e2e-hdd.yaml")
	image := alpineImage(t)
	images := newImageServer(t, "alpine.iso", image)
	root := instanceDevice(t, vm, "root")

	resp := p.insert(t, images.url)
	require.Equal(t, http.StatusNoContent, resp.status, "insert: %s", resp.body)

	// Run test: boot once from the CD and install to the root disk.
	resp = p.setBootOverride(t, "Once")
	require.Equal(t, http.StatusNoContent, resp.status, "boot once from the CD: %s", resp.body)

	c := p.powerOnWithConsole(t)
	menu := c.waitFor(t, 0, isoMenu, 3*time.Minute)
	c.installDisk(t, c.startAlpine(t, menu), image)

	require.Equal(t, http.StatusNoContent, p.reset(t, "ForceOff").status, "power off after the install")

	// Run test: eject the CD and boot from the root disk.
	resp = p.eject(t)
	require.Equal(t, http.StatusNoContent, resp.status, "eject: %s", resp.body)

	resp = p.setBootTarget(t, "Hdd", "Continuous")
	require.Equal(t, http.StatusNoContent, resp.status, "boot from the root disk: %s", resp.body)

	// Assert: every power on starts a new QEMU process with a new console, so it shows no old text.
	p.powerOnWithConsole(t).waitFor(t, 0, diskMenu, 3*time.Minute)

	// Run test: insert the CD again.
	require.Equal(t, http.StatusNoContent, p.reset(t, "ForceOff").status, "power off before the insert")

	resp = p.insert(t, images.url)
	require.Equal(t, http.StatusNoContent, resp.status, "insert again: %s", resp.body)

	enabled, _ := p.bootOverride(t)
	require.Equal(t, "Continuous", enabled, "the insert keeps the override")

	// Assert
	p.powerOnWithConsole(t).waitFor(t, 0, diskMenu, 3*time.Minute)
	require.Equal(t, root, instanceDevice(t, vm, "root"), "the proxy never changes the root disk")
}

func TestBoot_HddConflict(t *testing.T) {
	t.Parallel()

	// Setup
	vm := newVM(t)
	p := startProxy(t, vm, "testdata/profiles/e2e-hdd.yaml")

	instance, _, err := env.client.GetInstance(vm)
	require.NoError(t, err, "read the VM %s", vm)

	// A p2p network interface needs no network.
	instance.Devices["eth0"] = map[string]string{"type": "nic", "nictype": "p2p", "boot.priority": "10"}
	updateInstance(t, vm, instance.Writable())

	before, _, err := env.client.GetInstance(vm)
	require.NoError(t, err, "read the VM %s", vm)

	// Run test
	resp := p.setBootTarget(t, "Hdd", "Continuous")

	// Assert
	after, _, err := env.client.GetInstance(vm)
	require.NoError(t, err, "read the VM %s", vm)
	require.Equal(t, http.StatusConflict, resp.status, "the network interface could boot first: %s", resp.body)
	require.Contains(t, string(resp.body), "eth0", "the message names the device")
	require.Equal(t, before.Devices, after.Devices, "the refusal changes no device")
	require.NotContains(t, after.Config, "user.redfish.boot.target", "the refusal stores no target")

	// Run test: the operator fixes the boot order.
	after.Devices["eth0"]["boot.priority"] = "0"
	updateInstance(t, vm, after.Writable())

	resp = p.setBootTarget(t, "Hdd", "Continuous")

	// Assert
	require.Equal(t, http.StatusNoContent, resp.status, "the root disk boots first: %s", resp.body)
}

func updateInstance(t *testing.T, vm string, put api.InstancePut) {
	t.Helper()

	op, err := env.client.UpdateInstance(vm, put, "")
	require.NoError(t, err, "update the VM %s", vm)
	require.NoError(t, op.Wait(), "update the VM %s", vm)
}
