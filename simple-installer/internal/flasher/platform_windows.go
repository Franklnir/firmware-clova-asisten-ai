//go:build windows

package flasher

import (
	"fmt"
	"os/exec"
	"syscall"
)

func ConfigureInterfaceIP(ifaceName string) error {
	cmd := exec.Command("netsh", "interface", "ip", "set", "address",
		fmt.Sprintf("name=%s", ifaceName), "static", HostRAMIP, "255.255.255.252")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run()
}

func OpenBrowser(url string) {
	_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

func LaunchPath(path string) {
	_ = exec.Command("cmd", "/c", "start", "", path).Start()
}
