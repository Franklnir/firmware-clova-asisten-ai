//go:build linux || darwin

package flasher

import (
	"os/exec"
	"runtime"
)

func ConfigureInterfaceIP(ifaceName string) error {
	if runtime.GOOS == "darwin" {
		_ = exec.Command("ifconfig", ifaceName, HostRAMIP, "netmask", "255.255.255.252", "up").Run()
		return exec.Command("sudo", "-n", "ifconfig", ifaceName, HostRAMIP, "netmask", "255.255.255.252", "up").Run()
	}
	// Linux
	if err := exec.Command("ip", "addr", "replace", HostRAMIP+"/30", "dev", ifaceName).Run(); err == nil {
		return exec.Command("ip", "link", "set", ifaceName, "up").Run()
	}
	_ = exec.Command("sudo", "-n", "ip", "addr", "replace", HostRAMIP+"/30", "dev", ifaceName).Run()
	return exec.Command("sudo", "-n", "ip", "link", "set", ifaceName, "up").Run()
}

func OpenBrowser(url string) {
	if runtime.GOOS == "darwin" {
		_ = exec.Command("open", url).Start()
		return
	}
	_ = exec.Command("xdg-open", url).Start()
}

func LaunchPath(path string) {
	if runtime.GOOS == "darwin" {
		_ = exec.Command("open", path).Start()
		return
	}
	_ = exec.Command("xdg-open", path).Start()
}
