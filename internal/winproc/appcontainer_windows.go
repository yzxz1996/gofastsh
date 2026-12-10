//go:build windows

package winproc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"

	"gofastsh/internal/fence"
)

const (
	// AppContainerProfileName is the deterministic Windows AppContainer profile name used by gofastsh.
	AppContainerProfileName = "gofastsh.sandbox.v1"

	appContainerDisplayName = "gofastsh sandbox"
	appContainerDescription = "gofastsh Windows AppContainer kernel sandbox"

	// PROC_THREAD_ATTRIBUTE_SECURITY_CAPABILITIES attaches AppContainer SID and capabilities
	// atomically at CreateProcess time without CREATE_SUSPENDED / ResumeThread.
	procThreadAttributeSecurityCapabilities uintptr = 0x00020009

	// Well-known capability SID allowing outbound internet connections (HTTP/HTTPS/DNS) only.
	internetClientCapabilitySID = "S-1-15-3-1"

	// HRESULT_FROM_WIN32(ERROR_ALREADY_EXISTS)
	hresultAlreadyExists uint32 = 0x800700B7

	// TOKEN_INFORMATION_CLASS value for TokenIsAppContainer (Windows 8+).
	tokenIsAppContainer uint32 = 29

	// Specific file/directory full-control mask (avoids generic bit remapping on NTFS).
	fileAllAccessMask uint32 = 0x001F01FF

	// Windows ACE types.
	accessAllowedAceType uint8 = 0
	accessDeniedAceType  uint8 = 1

	// Private sandbox desktop access rights (least-privilege for user32.dll init inside AppContainer).
	desktopReadObjects  uint32 = 0x0001
	desktopCreateWindow uint32 = 0x0002
	desktopCreateMenu   uint32 = 0x0004
	desktopEnumerate    uint32 = 0x0040
	desktopWriteObjects uint32 = 0x0080
	desktopGenericAll   uint32 = 0x000F01FF
	uoiName             uint32 = 2

	appContainerDesktopMask uint32 = windows.READ_CONTROL |
		desktopReadObjects |
		desktopCreateWindow |
		desktopCreateMenu |
		desktopEnumerate |
		desktopWriteObjects
)

var (
	modUserenv                    = windows.NewLazySystemDLL("userenv.dll")
	procCreateAppContainerProfile = modUserenv.NewProc("CreateAppContainerProfile")
	procDeriveAppContainerSid     = modUserenv.NewProc("DeriveAppContainerSidFromAppContainerName")
	procGetAppContainerFolderPath = modUserenv.NewProc("GetAppContainerFolderPath")

	modAdvapi32 = windows.NewLazySystemDLL("advapi32.dll")
	procGetAce  = modAdvapi32.NewProc("GetAce")

	modUser32                   = windows.NewLazySystemDLL("user32.dll")
	procGetProcessWindowStation = modUser32.NewProc("GetProcessWindowStation")
	procGetUserObjectInfoW      = modUser32.NewProc("GetUserObjectInformationW")
	procCreateDesktopW          = modUser32.NewProc("CreateDesktopW")
	procCloseDesktop            = modUser32.NewProc("CloseDesktop")

	appContainerProfileMu  sync.Mutex
	cachedAppContainerSID  *windows.SID
	cachedAppContainerTemp string
	appContainerACLMu      sync.Mutex
)

// sidAndAttributes matches Win32 SID_AND_ATTRIBUTES on 32-bit and 64-bit Windows.
type sidAndAttributes struct {
	Sid        *windows.SID
	Attributes uint32
}

// securityCapabilities matches Win32 SECURITY_CAPABILITIES on 32-bit and 64-bit Windows.
type securityCapabilities struct {
	AppContainerSid *windows.SID
	Capabilities    *sidAndAttributes
	CapabilityCount uint32
	Reserved        uint32
}

// aceHeader matches Win32 ACE_HEADER.
type aceHeader struct {
	AceType  uint8
	AceFlags uint8
	AceSize  uint16
}

// accessAllowedAce matches the header prefix of Win32 ACCESS_ALLOWED_ACE / ACCESS_DENIED_ACE.
type accessAllowedAce struct {
	Header   aceHeader
	Mask     uint32
	SidStart uint32
}

// appContainerConfig carries resolved kernel AppContainer settings for a single process spawn.
type appContainerConfig struct {
	sid          *windows.SID
	capabilities []*windows.SID
	allowNet     bool
	tempDir      string
	grantDir     string
	desktopName  string
}

// sandboxDesktop holds a private, non-visible Win32 desktop owned by Runner that grants
// least-privilege desktop access to gofastsh's AppContainer SID so Win32/user32/.NET binaries
// (e.g. powershell.exe, whoami.exe) initialize cleanly without touching the host desktop.
type sandboxDesktop struct {
	handle   windows.Handle
	fullName string
}

func createSandboxDesktop(acSid *windows.SID, seq uint64) (*sandboxDesktop, error) {
	if acSid == nil || !acSid.IsValid() {
		return nil, errors.New("invalid AppContainer SID")
	}
	if err := procCreateDesktopW.Find(); err != nil {
		return nil, err
	}
	if err := procCloseDesktop.Find(); err != nil {
		return nil, err
	}

	tokUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("GetTokenUser: %w", err)
	}

	winstaName := currentWindowStationName()
	deskName := fmt.Sprintf("gofastsh_ac_%d_%d", os.Getpid(), seq)
	deskNamePtr, err := windows.UTF16PtrFromString(deskName)
	if err != nil {
		return nil, err
	}

	sddl := fmt.Sprintf(
		"D:(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;%s)(A;;0x%08x;;;%s)",
		tokUser.User.Sid.String(),
		appContainerDesktopMask,
		acSid.String(),
	)
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, fmt.Errorf("SecurityDescriptorFromString: %w", err)
	}
	sa := windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}

	hDesk, _, callErr := procCreateDesktopW.Call(
		uintptr(unsafe.Pointer(deskNamePtr)),
		0,
		0,
		0,
		uintptr(desktopGenericAll),
		uintptr(unsafe.Pointer(&sa)),
	)
	runtime.KeepAlive(sd)
	runtime.KeepAlive(deskNamePtr)
	if hDesk == 0 {
		return nil, fmt.Errorf("CreateDesktopW(%s): %w", deskName, callErr)
	}

	return &sandboxDesktop{
		handle:   windows.Handle(hDesk),
		fullName: winstaName + `\` + deskName,
	}, nil
}

func (d *sandboxDesktop) close() {
	if d == nil || d.handle == 0 {
		return
	}
	_, _, _ = procCloseDesktop.Call(uintptr(d.handle))
	d.handle = 0
}

func currentWindowStationName() string {
	if procGetProcessWindowStation.Find() != nil || procGetUserObjectInfoW.Find() != nil {
		return "WinSta0"
	}
	hWinsta, _, _ := procGetProcessWindowStation.Call()
	if hWinsta == 0 {
		return "WinSta0"
	}
	buf := make([]uint16, 256)
	var needed uint32
	r1, _, _ := procGetUserObjectInfoW.Call(
		hWinsta,
		uintptr(uoiName),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)*2),
		uintptr(unsafe.Pointer(&needed)),
	)
	if r1 == 0 {
		return "WinSta0"
	}
	name := strings.TrimSpace(windows.UTF16ToString(buf))
	if name == "" {
		return "WinSta0"
	}
	return name
}

// AppContainerAvailable reports whether the current Windows environment can create and
// run processes inside the real Windows kernel AppContainer sandbox.
func AppContainerAvailable() bool {
	sid, _, err := ensureAppContainerProfile()
	return err == nil && sid != nil
}

// AppContainerSIDString returns the string form (S-1-15-2-...) of gofastsh's AppContainer SID.
func AppContainerSIDString() (string, error) {
	sid, _, err := ensureAppContainerProfile()
	if err != nil {
		return "", err
	}
	return sid.String(), nil
}

// GrantWorkspaceACL idempotently grants the gofastsh AppContainer SID full read/write/execute
// access (with container+object inheritance) to dir. Drive/volume roots are always refused.
func GrantWorkspaceACL(dir string) error {
	sid, _, err := ensureAppContainerProfile()
	if err != nil {
		return err
	}
	return grantWorkspaceACL(dir, sid)
}

// RevokeWorkspaceACL removes any explicit gofastsh AppContainer SID ACE from dir (and propagates
// removal of inherited entries). Safe to call on directories that were never granted.
func RevokeWorkspaceACL(dir string) error {
	sid, _, err := ensureAppContainerProfile()
	if err != nil {
		return err
	}
	return revokeWorkspaceACL(dir, sid)
}

// isCurrentProcessInAppContainer checks TokenIsAppContainer (29) on the current process token.
// Windows does not permit nested AppContainer creation.
func isCurrentProcessInAppContainer() bool {
	var isAC uint32
	var retLen uint32
	err := windows.GetTokenInformation(
		windows.GetCurrentProcessToken(),
		tokenIsAppContainer,
		(*byte)(unsafe.Pointer(&isAC)),
		uint32(unsafe.Sizeof(isAC)),
		&retLen,
	)
	return err == nil && isAC != 0
}

// ensureAppContainerProfile creates (or retrieves) the deterministic gofastsh AppContainer profile
// and returns a Go-heap copy of its SID plus the profile's writable Temp directory (if available).
func ensureAppContainerProfile() (*windows.SID, string, error) {
	appContainerProfileMu.Lock()
	defer appContainerProfileMu.Unlock()

	if cachedAppContainerSID != nil {
		return cachedAppContainerSID, cachedAppContainerTemp, nil
	}

	if isCurrentProcessInAppContainer() {
		return nil, "", errors.New("current process is already inside an AppContainer")
	}

	if err := procCreateAppContainerProfile.Find(); err != nil {
		return nil, "", fmt.Errorf("CreateAppContainerProfile unavailable: %w", err)
	}
	if err := procDeriveAppContainerSid.Find(); err != nil {
		return nil, "", fmt.Errorf("DeriveAppContainerSidFromAppContainerName unavailable: %w", err)
	}

	namePtr, err := windows.UTF16PtrFromString(AppContainerProfileName)
	if err != nil {
		return nil, "", err
	}
	dispPtr, err := windows.UTF16PtrFromString(appContainerDisplayName)
	if err != nil {
		return nil, "", err
	}
	descPtr, err := windows.UTF16PtrFromString(appContainerDescription)
	if err != nil {
		return nil, "", err
	}

	var rawSid *windows.SID
	r1, _, _ := procCreateAppContainerProfile.Call(
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(unsafe.Pointer(dispPtr)),
		uintptr(unsafe.Pointer(descPtr)),
		0,
		0,
		uintptr(unsafe.Pointer(&rawSid)),
	)
	hr := uint32(r1)

	if hr == hresultAlreadyExists {
		rawSid = nil
		r2, _, _ := procDeriveAppContainerSid.Call(
			uintptr(unsafe.Pointer(namePtr)),
			uintptr(unsafe.Pointer(&rawSid)),
		)
		hr2 := uint32(r2)
		if hr2 != 0 {
			return nil, "", fmt.Errorf("DeriveAppContainerSidFromAppContainerName: HRESULT 0x%08x", hr2)
		}
	} else if hr != 0 {
		return nil, "", fmt.Errorf("CreateAppContainerProfile: HRESULT 0x%08x", hr)
	}

	if rawSid == nil || !rawSid.IsValid() {
		if rawSid != nil {
			_ = windows.FreeSid(rawSid)
		}
		return nil, "", errors.New("AppContainer profile returned invalid SID")
	}

	sidCopy, copyErr := rawSid.Copy()
	_ = windows.FreeSid(rawSid)
	if copyErr != nil {
		return nil, "", fmt.Errorf("copy AppContainer SID: %w", copyErr)
	}

	tempDir := resolveAppContainerTempDir(sidCopy)
	cachedAppContainerSID = sidCopy
	cachedAppContainerTemp = tempDir
	return cachedAppContainerSID, cachedAppContainerTemp, nil
}

// resolveAppContainerTempDir queries userenv.GetAppContainerFolderPath for sid and ensures
// its Temp subdirectory exists so sandboxed tools can create temporary files safely.
func resolveAppContainerTempDir(sid *windows.SID) string {
	if sid == nil || procGetAppContainerFolderPath.Find() != nil {
		return ""
	}
	sidStrPtr, err := windows.UTF16PtrFromString(sid.String())
	if err != nil {
		return ""
	}
	var rawPath *uint16
	r1, _, _ := procGetAppContainerFolderPath.Call(
		uintptr(unsafe.Pointer(sidStrPtr)),
		uintptr(unsafe.Pointer(&rawPath)),
	)
	if uint32(r1) != 0 || rawPath == nil {
		return ""
	}
	acFolder := windows.UTF16PtrToString(rawPath)
	windows.CoTaskMemFree(unsafe.Pointer(rawPath))
	if acFolder == "" {
		return ""
	}
	tempDir := filepath.Join(acFolder, "Temp")
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		return acFolder
	}
	return tempDir
}

// prepareAppContainer sets up the AppContainer profile, capability SIDs, scoped workspace ACL,
// and writable temp directory for a sandboxed command execution.
func prepareAppContainer(root, resolvedCwd string, allowNet bool) (*appContainerConfig, error) {
	acSid, acTempDir, err := ensureAppContainerProfile()
	if err != nil {
		return nil, err
	}

	var caps []*windows.SID
	if allowNet {
		netSid, err := windows.StringToSid(internetClientCapabilitySID)
		if err != nil {
			return nil, fmt.Errorf("StringToSid(%s): %w", internetClientCapabilitySID, err)
		}
		caps = []*windows.SID{netSid}
	}

	var grantDir string
	if strings.TrimSpace(root) != "" {
		f, err := fence.New(root)
		if err != nil {
			return nil, fmt.Errorf("canonicalize root %q: %w", root, err)
		}
		canonRoot := f.Root()
		if isDriveRoot(canonRoot) {
			return nil, fmt.Errorf("refusing AppContainer ACL grant on drive root %q", canonRoot)
		}
		if err := grantWorkspaceACL(canonRoot, acSid); err != nil {
			return nil, fmt.Errorf("grant workspace ACL on %q: %w", canonRoot, err)
		}
		grantDir = canonRoot
	} else if resolvedCwd != "" {
		canonCwd := canonicalizePathBestEffort(resolvedCwd)
		if !isDriveRoot(canonCwd) && !isProtectedHostRoot(canonCwd) {
			if err := grantWorkspaceACL(canonCwd, acSid); err != nil {
				return nil, fmt.Errorf("grant cwd ACL on %q: %w", canonCwd, err)
			}
			grantDir = canonCwd
		}
	}

	// Prefer the AppContainer profile's dedicated AC\Temp directory; fall back to granted workspace
	// only if GetAppContainerFolderPath was unavailable.
	tempDir := acTempDir
	if tempDir == "" && grantDir != "" {
		fallbackTmp := filepath.Join(grantDir, ".gofastsh-tmp")
		if err := os.MkdirAll(fallbackTmp, 0o755); err == nil {
			tempDir = fallbackTmp
		} else {
			tempDir = grantDir
		}
	}

	return &appContainerConfig{
		sid:          acSid,
		capabilities: caps,
		allowNet:     allowNet,
		tempDir:      tempDir,
		grantDir:     grantDir,
	}, nil
}

func canonicalizePathBestEffort(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func canonicalizeACLDir(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", errors.New("empty directory path")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve directory %q: %w", dir, err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	canon := filepath.Clean(abs)
	if isDriveRoot(canon) {
		return "", fmt.Errorf("refusing to modify ACL on drive or volume root %q", canon)
	}
	info, err := os.Stat(canon)
	if err != nil {
		return "", fmt.Errorf("stat directory %q: %w", canon, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("path %q is not a directory", canon)
	}
	return canon, nil
}

func isDriveRoot(canon string) bool {
	if canon == "" {
		return true
	}
	if filepath.Dir(canon) == canon {
		return true
	}
	vol := filepath.VolumeName(canon)
	if vol != "" && strings.EqualFold(strings.TrimRight(canon, `\/`), strings.TrimRight(vol, `\/`)) {
		return true
	}
	return false
}

// isProtectedHostRoot prevents automatic cwd-based ACL grants (when --root is unset)
// from ever touching sensitive host root directories like %USERPROFILE%, %SystemRoot%, or %TEMP%.
func isProtectedHostRoot(canon string) bool {
	if canon == "" {
		return true
	}
	candidates := []string{
		os.Getenv("USERPROFILE"),
		os.Getenv("SystemRoot"),
		os.Getenv("WINDIR"),
		os.Getenv("ProgramFiles"),
		os.Getenv("ProgramFiles(x86)"),
		os.Getenv("ProgramData"),
		os.Getenv("LOCALAPPDATA"),
		os.Getenv("APPDATA"),
		os.TempDir(),
	}
	if sysDrive := strings.TrimSpace(os.Getenv("SystemDrive")); sysDrive != "" {
		candidates = append(candidates, filepath.Join(sysDrive+`\`, "Users"))
	}
	for _, raw := range candidates {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.EqualFold(canon, canonicalizePathBestEffort(raw)) {
			return true
		}
	}
	return false
}

func grantWorkspaceACL(dir string, acSid *windows.SID) error {
	if acSid == nil || !acSid.IsValid() {
		return errors.New("invalid AppContainer SID")
	}
	canon, err := canonicalizeACLDir(dir)
	if err != nil {
		return err
	}

	appContainerACLMu.Lock()
	defer appContainerACLMu.Unlock()

	sd, err := windows.GetNamedSecurityInfo(
		canon,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION,
	)
	if err != nil {
		return fmt.Errorf("GetNamedSecurityInfo(%q): %w", canon, err)
	}

	if sd == nil {
		return fmt.Errorf("GetNamedSecurityInfo(%q): empty security descriptor", canon)
	}
	oldDACL, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("extract DACL(%q): %w", canon, err)
	}
	if oldDACL == nil {
		// A NULL DACL grants unrestricted access; never replace it with a single-ACE DACL.
		runtime.KeepAlive(sd)
		return nil
	}
	if daclHasWorkspaceGrant(oldDACL, acSid, fileAllAccessMask) {
		runtime.KeepAlive(sd)
		return nil
	}

	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(acSid)

	ea := []windows.EXPLICIT_ACCESS{
		{
			AccessPermissions: windows.ACCESS_MASK(fileAllAccessMask),
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(acSid),
			},
		},
	}

	newDACL, err := windows.ACLFromEntries(ea, oldDACL)
	runtime.KeepAlive(sd)
	if err != nil {
		return fmt.Errorf("ACLFromEntries(%q): %w", canon, err)
	}

	if err := windows.SetNamedSecurityInfo(
		canon,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION,
		nil,
		nil,
		newDACL,
		nil,
	); err != nil {
		return fmt.Errorf("SetNamedSecurityInfo(%q): %w", canon, err)
	}
	return nil
}

func revokeWorkspaceACL(dir string, acSid *windows.SID) error {
	if acSid == nil || !acSid.IsValid() {
		return errors.New("invalid AppContainer SID")
	}
	canon, err := canonicalizeACLDir(dir)
	if err != nil {
		return err
	}

	appContainerACLMu.Lock()
	defer appContainerACLMu.Unlock()

	sd, err := windows.GetNamedSecurityInfo(
		canon,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION,
	)
	if err != nil {
		return fmt.Errorf("GetNamedSecurityInfo(%q): %w", canon, err)
	}
	if sd == nil {
		return nil
	}

	oldDACL, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("extract DACL(%q): %w", canon, err)
	}
	if oldDACL == nil || !daclHasExplicitSID(oldDACL, acSid) {
		runtime.KeepAlive(sd)
		return nil
	}

	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(acSid)

	ea := []windows.EXPLICIT_ACCESS{
		{
			AccessMode: windows.REVOKE_ACCESS,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(acSid),
			},
		},
	}

	newDACL, err := windows.ACLFromEntries(ea, oldDACL)
	runtime.KeepAlive(sd)
	if err != nil {
		return fmt.Errorf("ACLFromEntries revoke(%q): %w", canon, err)
	}

	if err := windows.SetNamedSecurityInfo(
		canon,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION,
		nil,
		nil,
		newDACL,
		nil,
	); err != nil {
		return fmt.Errorf("SetNamedSecurityInfo revoke(%q): %w", canon, err)
	}
	return nil
}

func daclHasWorkspaceGrant(dacl *windows.ACL, targetSid *windows.SID, wantMask uint32) bool {
	if dacl == nil || targetSid == nil || procGetAce.Find() != nil {
		return false
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var acePtr unsafe.Pointer
		r1, _, _ := procGetAce.Call(
			uintptr(unsafe.Pointer(dacl)),
			uintptr(i),
			uintptr(unsafe.Pointer(&acePtr)),
		)
		if r1 == 0 || acePtr == nil {
			continue
		}
		ace := (*accessAllowedAce)(acePtr)
		aceSid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !aceSid.IsValid() || !aceSid.Equals(targetSid) {
			continue
		}
		if ace.Header.AceType == accessDeniedAceType {
			return false
		}
		if ace.Header.AceType != accessAllowedAceType {
			continue
		}
		if ace.Header.AceFlags&uint8(windows.INHERIT_ONLY_ACE) != 0 {
			continue
		}
		if ace.Header.AceFlags&uint8(windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT) != uint8(windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT) {
			continue
		}
		if (ace.Mask&wantMask) == wantMask || ace.Mask == windows.GENERIC_ALL {
			return true
		}
	}
	return false
}

func daclHasExplicitSID(dacl *windows.ACL, targetSid *windows.SID) bool {
	if dacl == nil || targetSid == nil || procGetAce.Find() != nil {
		return false
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var acePtr unsafe.Pointer
		r1, _, _ := procGetAce.Call(
			uintptr(unsafe.Pointer(dacl)),
			uintptr(i),
			uintptr(unsafe.Pointer(&acePtr)),
		)
		if r1 == 0 || acePtr == nil {
			continue
		}
		ace := (*accessAllowedAce)(acePtr)
		if ace.Header.AceType != accessAllowedAceType && ace.Header.AceType != accessDeniedAceType {
			continue
		}
		if ace.Header.AceFlags&uint8(windows.INHERITED_ACE) != 0 {
			continue
		}
		aceSid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if aceSid.IsValid() && aceSid.Equals(targetSid) {
			return true
		}
	}
	return false
}

// shouldFallbackFromAppContainer reports whether a CreateProcess error with AppContainer
// should gracefully degrade to restricted Job+Env isolation (e.g. nested container,
// unsupported OS, or non-package-readable external executable) rather than failing outright.
func shouldFallbackFromAppContainer(err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, windows.ERROR_FILE_NOT_FOUND),
		errors.Is(err, windows.ERROR_PATH_NOT_FOUND),
		errors.Is(err, windows.ERROR_DIRECTORY),
		errors.Is(err, windows.ERROR_BAD_EXE_FORMAT),
		errors.Is(err, windows.ERROR_ELEVATION_REQUIRED):
		return false
	default:
		return true
	}
}
