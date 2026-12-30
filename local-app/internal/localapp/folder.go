package localapp

import (
	"os/exec"
	"runtime"
)

// openFolder launches the operating system's file manager. It is started in
// the background so a file manager (or xdg-open waiting for a desktop portal)
// can never block the local API.
func openFolder(path string) error {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.Command("open", path)
	case "windows":
		command = exec.Command("explorer.exe", path)
	default:
		command = exec.Command("xdg-open", path)
	}
	if err := command.Start(); err != nil {
		return err
	}
	go func() { _ = command.Wait() }()
	return nil
}
