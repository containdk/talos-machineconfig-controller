//go:build e2e

package standalone

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// isoSHA256 pins the installation media of talosFrom, from its release.
var isoSHA256 = map[string]string{
	"amd64": "8f426aa9fca789a434b24bb64714cb53e8aa5b08d70e9c645554cac24972db4f",
	"arm64": "55113c8746acd4a30a17e4eafe4c9517dee1d3e9e9d6eef29af7da88fecb97e5",
}

// vm is one QEMU machine on user networking, which needs no root and touches
// no network of the host. Its ports are forwarded from 127.0.0.1.
type vm struct {
	talosAddr string
	webAddr   string
}

func startVM(t *testing.T, dir string) vm {
	t.Helper()
	iso := installationMedia(t)
	disk := filepath.Join(dir, "disk.qcow2")
	out, err := exec.CommandContext(t.Context(), "qemu-img", "create", "-q", "-f", "qcow2", disk, "8G").CombinedOutput()
	require.NoError(t, err, "%s", out)

	v := vm{talosAddr: freeAddr(t), webAddr: freeAddr(t)}
	accel := map[string]string{"darwin": "hvf", "linux": "kvm"}[runtime.GOOS]
	require.NotEmpty(t, accel, "no accelerator is known for %s", runtime.GOOS)
	args := []string{
		"-name", "tmcc-e2e-standalone", "-accel", accel, "-cpu", "host", "-smp", "2", "-m", "2048",
		"-drive", "if=none,id=disk,format=qcow2,file=" + disk, "-device", "virtio-blk-pci,drive=disk,bootindex=1",
		"-drive", "if=none,id=iso,media=cdrom,readonly=on,format=raw,file=" + iso,
		"-device", "virtio-scsi-pci", "-device", "scsi-cd,drive=iso,bootindex=2",
		"-netdev", fmt.Sprintf("user,id=net,hostfwd=tcp:%s-:50000,hostfwd=tcp:%s-:8080", v.talosAddr, v.webAddr),
		"-device", "virtio-net-pci,netdev=net", "-device", "virtio-rng-pci",
		"-display", "none", "-monitor", "none", "-serial", "file:" + filepath.Join(dir, "console.log"),
	}
	binary := "qemu-system-x86_64"
	if runtime.GOARCH == "arm64" {
		binary = "qemu-system-aarch64"
		args = append(args, armFirmware(t, dir)...)
	} else {
		args = append(args, "-machine", "q35")
	}
	path, err := exec.LookPath(binary)
	require.NoError(t, err, "QEMU is required")
	stderr, err := os.Create(filepath.Join(dir, "qemu.log"))
	require.NoError(t, err)
	// Not CommandContext: the machine has to outlive the subtest that starts it.
	cmd := exec.Command(path, args...) //nolint:noctx // it outlives the context
	cmd.Stderr = stderr
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
		_ = stderr.Close()
		t.Log("removed the virtual machine")
	})
	select {
	case <-exited:
		b, _ := os.ReadFile(stderr.Name())
		require.FailNow(t, "QEMU exited at once", "%s", b)
	case <-time.After(2 * time.Second):
	}
	return v
}

// armFirmware returns the UEFI flash of an arm64 machine, which has no other
// firmware to boot with.
func armFirmware(t *testing.T, dir string) []string {
	t.Helper()
	for _, code := range []string{
		"/opt/homebrew/share/qemu/edk2-aarch64-code.fd",
		"/usr/share/AAVMF/AAVMF_CODE.fd",
		"/usr/share/qemu/edk2-aarch64-code.fd",
	} {
		if _, err := os.Stat(code); err != nil {
			continue
		}
		vars := filepath.Join(dir, "vars.fd")
		require.NoError(t, os.WriteFile(vars, nil, 0o600))
		require.NoError(t, os.Truncate(vars, 64<<20))
		return []string{
			"-machine", "virt,gic-version=max",
			"-drive", "if=pflash,format=raw,unit=0,readonly=on,file=" + code,
			"-drive", "if=pflash,format=raw,unit=1,file=" + vars,
		}
	}
	require.FailNow(t, "no arm64 UEFI firmware found; it comes with QEMU")
	return nil
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

// installationMedia returns the ISO of talosFrom from the cache, downloading
// it once.
func installationMedia(t *testing.T) string {
	t.Helper()
	want := isoSHA256[runtime.GOARCH]
	require.NotEmpty(t, want, "no installation media is pinned for %s", runtime.GOARCH)
	cache := os.Getenv("E2E_CACHE")
	if cache == "" {
		cache = filepath.Join(repoRoot, "bin", "e2e")
	}
	cache, err := filepath.Abs(cache)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(cache, 0o750))
	path := filepath.Join(cache, fmt.Sprintf("metal-%s-%s.iso", talosFrom, runtime.GOARCH))
	if sum(path) == want {
		return path
	}
	url := fmt.Sprintf("https://github.com/siderolabs/talos/releases/download/%s/metal-%s.iso", talosFrom, runtime.GOARCH)
	t.Logf("downloading %s", url)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	f, err := os.CreateTemp(cache, "iso-*")
	require.NoError(t, err)
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = io.Copy(f, resp.Body)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, want, sum(f.Name()), "the checksum of the installation media")
	require.NoError(t, os.Rename(f.Name(), path))
	return path
}

func sum(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}
