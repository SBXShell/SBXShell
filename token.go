package main

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modadvapi32               = windows.NewLazySystemDLL("advapi32.dll")
	procCreateRestrictedToken = modadvapi32.NewProc("CreateRestrictedToken")
)

const (
	disableMaxPrivilegeFlag = 0x00000001
	sandboxInertFlag        = 0x00000002
	// writeRestrictedFlag is WRITE_RESTRICTED: the restricting SIDs are then
	// consulted for write-class access only. This is the whole trick — reads
	// keep working with the caller's ordinary groups, while every write must
	// also be allowed by a restricting SID.
	writeRestrictedFlag = 0x00000008
)

// tokenMandatoryLabel mirrors TOKEN_MANDATORY_LABEL, which x/sys does not
// export. The SID it points at must live in the same buffer as the struct.
type tokenMandatoryLabel struct {
	Label windows.SIDAndAttributes
}

// tokenDefaultDACL mirrors TOKEN_DEFAULT_DACL.
type tokenDefaultDACL struct {
	DefaultDacl *windows.ACL
}

// sandboxToken is the restricted copy of the caller's own token that the child
// will run under.
type sandboxToken struct {
	token     windows.Token
	integrity string // integrity SID read back from the token
	// restricted reports whether the token carried restricting SIDs, i.e.
	// whether writes are confined to the capability allowlists.
	restricted bool
}

func (t *sandboxToken) Close() {
	if t == nil || t.token == 0 {
		return
	}
	t.token.Close()
	t.token = 0
}

// newSandboxToken derives a restricted token from the current process token and,
// unless the level is medium, lowers (or raises) it to that integrity level.
// Deriving the token from our own is what lets an unelevated user call
// CreateProcessAsUser without SeAssignPrimaryTokenPrivilege.
//
// restricting lists the capability SIDs whose allowlists the child may write to.
// A non-nil slice switches the token to write-restricted mode; the logon SID and
// Everyone are always added, because DLL initialization, CNG and the per-logon
// objects (window station, desktop) are reached through them and fail to
// initialize otherwise.
func newSandboxToken(cfg *Config, restricting []*windows.SID) (*sandboxToken, error) {
	level := cfg.Level()
	writeRestricted := cfg.writeRestricted()

	self, err := openCurrentToken()
	if err != nil {
		return nil, err
	}
	defer self.Close()

	flags := uint32(0)
	if cfg.disableMaxPrivilege() {
		flags |= disableMaxPrivilegeFlag
	}
	if cfg.Token.SandboxInert {
		flags |= sandboxInertFlag
	}

	denyOnly, err := sidArray(cfg.Token.DenyOnlySids, windows.SE_GROUP_USE_FOR_DENY_ONLY)
	if err != nil {
		return nil, err
	}
	restrict, err := sidArray(cfg.Token.RestrictedSids, 0)
	if err != nil {
		return nil, err
	}

	var capabilityEntries []windows.SIDAndAttributes
	if writeRestricted {
		flags |= writeRestrictedFlag
		capabilityEntries, err = restrictingSIDs(self, restricting)
		if err != nil {
			return nil, err
		}
		restrict = append(restrict, capabilityEntries...)
	}

	var newToken windows.Token
	r1, _, callErr := procCreateRestrictedToken.Call(
		uintptr(self),
		uintptr(flags),
		uintptr(len(denyOnly)), slicePointer(denyOnly),
		uintptr(0), uintptr(0), // PrivilegesToDelete
		uintptr(len(restrict)), slicePointer(restrict),
		uintptr(unsafe.Pointer(&newToken)),
	)
	if r1 == 0 {
		return nil, fmt.Errorf("CreateRestrictedToken: %w", winError(callErr))
	}

	out := &sandboxToken{token: newToken, restricted: writeRestricted}

	if writeRestricted {
		// Objects the child creates itself get the token's default DACL. Without
		// a capability SID in it, the child cannot even write to what it just
		// created (the second, restricting pass finds no matching ACE).
		if err := grantTokenDefaultDACL(newToken, restricting); err != nil {
			newToken.Close()
			return nil, err
		}
	}

	if level.touchesToken() {
		if err := setTokenIntegrity(newToken, level); err != nil {
			newToken.Close()
			return nil, err
		}
	}

	integrity, err := tokenIntegrity(newToken)
	if err != nil {
		newToken.Close()
		return nil, err
	}
	out.integrity = integrity
	if level.touchesToken() && integrity != level.sid() {
		newToken.Close()
		return nil, fmt.Errorf("token integrity is %s after downgrade to %q, want %s", integrity, level, level.sid())
	}

	return out, nil
}

// restrictingSIDs builds the restricting group list: the caller's logon SID,
// Everyone, and the capability SIDs of the granted paths.
func restrictingSIDs(self windows.Token, extra []*windows.SID) ([]windows.SIDAndAttributes, error) {
	logon, err := logonSID(self)
	if err != nil {
		return nil, err
	}
	world, err := everyoneSID()
	if err != nil {
		return nil, err
	}
	out := []windows.SIDAndAttributes{
		{Sid: logon, Attributes: 0},
		{Sid: world, Attributes: 0},
	}
	for _, sid := range extra {
		if sid != nil {
			out = append(out, windows.SIDAndAttributes{Sid: sid, Attributes: 0})
		}
	}
	return out, nil
}

// logonSID extracts the token's logon session SID (S-1-5-5-x-y, marked
// SE_GROUP_LOGON_ID). The returned SID is a private copy.
func logonSID(tok windows.Token) (*windows.SID, error) {
	groups, err := tok.GetTokenGroups()
	if err != nil {
		return nil, fmt.Errorf("GetTokenInformation(TokenGroups): %w", err)
	}
	count := int(groups.GroupCount)
	if count == 0 {
		return nil, errors.New("current token has no group list, so it has no logon SID")
	}
	entries := unsafe.Slice(&groups.Groups[0], count)
	for _, group := range entries {
		if group.Sid == nil {
			continue
		}
		if group.Attributes&windows.SE_GROUP_LOGON_ID != windows.SE_GROUP_LOGON_ID {
			continue
		}
		// Copy out of the token-information buffer.
		sid, err := windows.StringToSid(group.Sid.String())
		if err != nil {
			return nil, fmt.Errorf("logon SID: %w", err)
		}
		return sid, nil
	}
	return nil, errors.New("current token carries no logon SID (SE_GROUP_LOGON_ID)")
}

// grantTokenDefaultDACL merges a full-access ACE for each capability SID into
// the token's default DACL, so objects the child creates stay writable to it.
func grantTokenDefaultDACL(tok windows.Token, sids []*windows.SID) error {
	var size uint32
	err := windows.GetTokenInformation(tok, windows.TokenDefaultDacl, nil, 0, &size)
	if size == 0 {
		return fmt.Errorf("GetTokenInformation(TokenDefaultDacl): %w", winError(err))
	}
	buf := make([]byte, size)
	if err := windows.GetTokenInformation(tok, windows.TokenDefaultDacl, &buf[0], size, &size); err != nil {
		return fmt.Errorf("GetTokenInformation(TokenDefaultDacl): %w", err)
	}
	current := (*tokenDefaultDACL)(unsafe.Pointer(&buf[0]))

	entries := make([]windows.EXPLICIT_ACCESS, 0, len(sids))
	for _, sid := range sids {
		if sid == nil {
			continue
		}
		entries = append(entries, explicitAccess(sid, windows.GRANT_ACCESS, fileAllAccessRight, windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT))
	}
	if len(entries) == 0 {
		return nil
	}
	acl, err := windows.ACLFromEntries(entries, current.DefaultDacl)
	if err != nil {
		return fmt.Errorf("SetEntriesInAcl(token default DACL): %w", err)
	}
	info := tokenDefaultDACL{DefaultDacl: acl}
	if err := windows.SetTokenInformation(tok, windows.TokenDefaultDacl, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return fmt.Errorf("SetTokenInformation(TokenDefaultDacl): %w", err)
	}
	runtime.KeepAlive(acl)
	runtime.KeepAlive(buf)
	return nil
}

// openCurrentToken opens this process's token for deriving a sandbox token.
//
// The access mask matters more than it looks: the handle returned by
// CreateRestrictedToken carries the source handle's access, and
// SetTokenInformation(TokenIntegrityLevel) needs TOKEN_ADJUST_DEFAULT on the
// token it modifies. Asking for only DUPLICATE|ASSIGN_PRIMARY|QUERY produces a
// restricted token whose integrity level can never be changed (the downgrade
// then fails with ERROR_ACCESS_DENIED).
func openCurrentToken() (windows.Token, error) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ALL_ACCESS, &tok); err == nil {
		return tok, nil
	}
	// Oddly restricted tokens may not grant TOKEN_ALL_ACCESS; ask for exactly
	// what this tool needs.
	const minimum = windows.TOKEN_DUPLICATE | windows.TOKEN_ASSIGN_PRIMARY |
		windows.TOKEN_QUERY | windows.TOKEN_ADJUST_DEFAULT
	if err := windows.OpenProcessToken(windows.CurrentProcess(), minimum, &tok); err != nil {
		return 0, fmt.Errorf("OpenProcessToken: %w", err)
	}
	return tok, nil
}

// setTokenIntegrity writes a mandatory label into the token itself.
func setTokenIntegrity(tok windows.Token, level Integrity) error {
	sidStr := level.sid()
	sid, err := windows.StringToSid(sidStr)
	if err != nil {
		return fmt.Errorf("integrity SID %s: %w", sidStr, err)
	}
	sidLen := windows.GetLengthSid(sid)
	header := unsafe.Sizeof(tokenMandatoryLabel{})

	buf := make([]byte, int(header)+int(sidLen))
	label := (*tokenMandatoryLabel)(unsafe.Pointer(&buf[0]))
	label.Label.Attributes = windows.SE_GROUP_INTEGRITY
	label.Label.Sid = (*windows.SID)(unsafe.Pointer(&buf[header]))
	copy(
		unsafe.Slice((*byte)(unsafe.Pointer(label.Label.Sid)), sidLen),
		unsafe.Slice((*byte)(unsafe.Pointer(sid)), sidLen),
	)

	if err := windows.SetTokenInformation(tok, windows.TokenIntegrityLevel, &buf[0], uint32(len(buf))); err != nil {
		switch {
		case errors.Is(err, windows.ERROR_ACCESS_DENIED):
			return fmt.Errorf("SetTokenInformation(TokenIntegrityLevel=%s): %w: the derived token handle lacks TOKEN_ADJUST_DEFAULT", level, err)
		case errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD):
			return fmt.Errorf("SetTokenInformation(TokenIntegrityLevel=%s): %w: raising a token to %s requires SeTcbPrivilege, which normally only SYSTEM holds", level, err, level)
		}
		return fmt.Errorf("SetTokenInformation(TokenIntegrityLevel=%s): %w", level, err)
	}
	return nil
}

// tokenIntegrity reads the mandatory label SID back out of a token.
func tokenIntegrity(tok windows.Token) (string, error) {
	var size uint32
	err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, nil, 0, &size)
	if size == 0 {
		return "", fmt.Errorf("GetTokenInformation(TokenIntegrityLevel): %w", winError(err))
	}
	buf := make([]byte, size)
	if err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, &buf[0], size, &size); err != nil {
		return "", fmt.Errorf("GetTokenInformation(TokenIntegrityLevel): %w", err)
	}
	label := (*tokenMandatoryLabel)(unsafe.Pointer(&buf[0]))
	return label.Label.Sid.String(), nil
}

// sidArray parses SID strings into a SID_AND_ATTRIBUTES slice.
func sidArray(sids []string, attributes uint32) ([]windows.SIDAndAttributes, error) {
	out := make([]windows.SIDAndAttributes, 0, len(sids))
	for _, s := range sids {
		sid, err := windows.StringToSid(s)
		if err != nil {
			return nil, fmt.Errorf("invalid SID %q: %w", s, err)
		}
		out = append(out, windows.SIDAndAttributes{Sid: sid, Attributes: attributes})
	}
	return out, nil
}

func slicePointer[T any](s []T) uintptr {
	if len(s) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&s[0]))
}

// winError normalises the error returned by LazyProc.Call.
func winError(err error) error {
	if err == nil {
		return errors.New("call failed with no error information")
	}
	if errno, ok := err.(syscall.Errno); ok && errno == 0 {
		return errors.New("call failed with no error information")
	}
	return err
}
