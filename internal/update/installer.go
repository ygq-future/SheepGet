package update

import (
	"fmt"
	"os"

	"sheep-get/internal/sys"
)

// LaunchInstaller launches the setup installer executable using the OS desktop shell.
func LaunchInstaller(installerPath string) error {
	if _, err := os.Stat(installerPath); err != nil {
		return fmt.Errorf("installer file not found: %w", err)
	}
	if err := sys.OpenFile(installerPath); err != nil {
		return fmt.Errorf("failed to launch installer: %w", err)
	}
	return nil
}
