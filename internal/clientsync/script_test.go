package clientsync

import (
	"os/exec"
	"testing"
)

// Run the actual catalog and TOML builders without the interactive installer.
func TestSyncReasoningDefaults(t *testing.T) {
	for _, shell := range []string{"powershell.exe", "pwsh"} {
		t.Run(shell, func(t *testing.T) {
			path, err := exec.LookPath(shell)
			if err != nil {
				t.Skip("PowerShell not installed")
			}
			cmd := exec.Command(path, "-NoProfile", "-NonInteractive", "-File", "testdata/reasoning.ps1", t.TempDir())
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		})
	}
}
