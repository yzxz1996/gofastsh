//go:build windows

package winproc

import "golang.org/x/sys/windows"

var (
	kernel32DLL = windows.NewLazySystemDLL("kernel32.dll")
	procGetACP  = kernel32DLL.NewProc("GetACP")
	procGetOEMCP = kernel32DLL.NewProc("GetOEMCP")
)

func detectSystemCodePage() (acp uint32, oemcp uint32) {
	if err := procGetACP.Find(); err == nil {
		r1, _, _ := procGetACP.Call()
		acp = uint32(r1)
	}
	if err := procGetOEMCP.Find(); err == nil {
		r1, _, _ := procGetOEMCP.Call()
		oemcp = uint32(r1)
	}
	return acp, oemcp
}
