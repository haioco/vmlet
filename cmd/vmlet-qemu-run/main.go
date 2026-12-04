// Command vmlet-qemu-run is the systemd ExecStart helper for QEMU guests. It
// reads the per-VM spec.json and execs qemu-system-x86_64, so the unit is a
// one-line template and the argv is rebuilt deterministically by Go code.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/haioco/vmlet/internal/qemu"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: vmlet-qemu-run <vm-id>")
		os.Exit(2)
	}
	vmID := os.Args[1]
	root := os.Getenv("VMLET_QEMU_STATE_ROOT")
	if root == "" {
		root = "/opt/vmlet/data/qemu"
	}
	specPath := filepath.Join(root, vmID, "spec.json")
	data, err := os.ReadFile(specPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read %s: %v\n", specPath, err)
		os.Exit(1)
	}
	var spec qemu.Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		fmt.Fprintf(os.Stderr, "parse %s: %v\n", specPath, err)
		os.Exit(1)
	}
	argv, err := qemu.BuildArgv(spec)
	if err != nil {
		fmt.Fprintf(os.Stderr, "build qemu argv: %v\n", err)
		os.Exit(1)
	}
	bin := os.Getenv("VMLET_QEMU_BIN")
	if bin == "" {
		bin = "qemu-system-x86_64"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "find qemu binary %s: %v\n", bin, err)
		os.Exit(1)
	}
	argv[0] = path
	if err := syscall.Exec(path, argv, os.Environ()); err != nil {
		fmt.Fprintf(os.Stderr, "exec %s: %v\n", path, err)
		os.Exit(1)
	}
}
