//go:build !windows

package winproc

import "errors"

// AppContainerProfileName is the deterministic Windows AppContainer profile name used by gofastsh.
const AppContainerProfileName = "gofastsh.sandbox.v1"

// AppContainerAvailable reports whether the Windows kernel AppContainer sandbox is available.
func AppContainerAvailable() bool {
	return false
}

// AppContainerSIDString returns the string form of gofastsh's AppContainer SID on Windows.
func AppContainerSIDString() (string, error) {
	return "", errors.New("AppContainer requires Windows")
}

// GrantWorkspaceACL grants the gofastsh AppContainer SID access to dir on Windows.
func GrantWorkspaceACL(dir string) error {
	return errors.New("AppContainer requires Windows")
}

// RevokeWorkspaceACL revokes any explicit gofastsh AppContainer SID ACE from dir on Windows.
func RevokeWorkspaceACL(dir string) error {
	return errors.New("AppContainer requires Windows")
}
