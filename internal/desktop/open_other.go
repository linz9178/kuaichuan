//go:build !windows

package desktop

import "os/exec"

func openFolderInExplorer(dir string) error {
	return exec.Command("xdg-open", dir).Start()
}

func revealFileInExplorer(path string) error {
	return exec.Command("xdg-open", path).Start()
}
