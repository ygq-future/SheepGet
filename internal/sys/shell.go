package sys

import (
	"fmt"
	"os/exec"
	"runtime"
)

// StartDetached 启动外部进程并在后台回收其退出状态，避免在 Unix 上产生僵尸进程或在 Windows 上泄漏进程句柄。
func StartDetached(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

// OpenFile 使用操作系统默认关联程序打开文件（或可执行安装器）。
func OpenFile(filePath string) error {
	switch runtime.GOOS {
	case "windows":
		return StartDetached("cmd", "/c", "start", "", filePath)
	case "darwin":
		return StartDetached("open", filePath)
	case "linux":
		return StartDetached("xdg-open", filePath)
	default:
		return fmt.Errorf("unsupported platform: %s", runtime.GOOS)
	}
}

// OpenFolder 使用系统文件管理器打开指定目录。
func OpenFolder(folderPath string) error {
	switch runtime.GOOS {
	case "windows":
		return StartDetached("explorer", folderPath)
	case "darwin":
		return StartDetached("open", folderPath)
	default:
		return StartDetached("xdg-open", folderPath)
	}
}

// RevealPath 在系统文件管理器中定位并选中指定路径。
func RevealPath(targetPath string) error {
	switch runtime.GOOS {
	case "windows":
		return StartDetached("explorer", "/select,", targetPath)
	case "darwin":
		return StartDetached("open", "-R", targetPath)
	default:
		return StartDetached("xdg-open", targetPath)
	}
}
