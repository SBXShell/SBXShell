package main

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// A capability SID is the addressable identity a write allowlist is attached
// to. Nothing about the SID is secret: its power comes only from the ACEs that
// name it (which exist only on the paths sbxshell granted) and from the tokens
// that carry it as a *restricting* SID. Because the token is
// WRITE_RESTRICTED, the restricting SIDs are consulted for write-class access
// only, so reads keep working exactly as they do for the parent process.
//
// The SID is derived from the canonical, lower-cased path so that every run
// against the same directory mints the same identity. That is what makes
// repeated launches converge on one ACE set instead of stacking a new allow
// entry per run. `-sidcache` stores the value anyway: it keeps the identity
// stable if the derivation is ever revised, and it makes the mapping auditable.
//
// Shape: S-1-4-<a>-<b> (SECURITY_NON_UNIQUE_AUTHORITY), with the two
// sub-authorities clamped to 30 bits. S-1-4 is not a stylistic choice:
// CreateRestrictedToken rejects an S-1-15-3-1024-* capability SID with
// ERROR_INVALID_PARAMETER, so the AppContainer-style capability SID cannot be
// used as a restricting SID. S-1-4 is what the DSH reference implementation
// uses for exactly this reason.
const (
	// workspaceSIDSalt and tempSIDSalt domain-separate the two hash inputs, so a
	// temp directory can never collide with a workspace identity.
	workspaceSIDSalt = ""
	tempSIDSalt      = "temp\x00"

	// sidSubAuthorityMax clamps a 32-bit digest word into the 30-bit range the
	// capability shape uses.
	sidSubAuthorityMax = 1<<30 - 1
)

// deriveCapabilitySID hashes a canonical path into the S-1-4-a-b form. A non
// empty salt produces the S-1-4-a-b-1 variant, whose third sub-authority
// domain-separates temp identities from every workspace identity.
func deriveCapabilitySID(salt, canonicalPath string) string {
	sum := sha256.Sum256([]byte(salt + strings.ToLower(canonicalPath)))
	first := binary.LittleEndian.Uint32(sum[0:4])%sidSubAuthorityMax + 1
	second := binary.LittleEndian.Uint32(sum[4:8])%sidSubAuthorityMax + 1
	if salt == "" {
		return fmt.Sprintf("S-1-4-%d-%d", first, second)
	}
	return fmt.Sprintf("S-1-4-%d-%d-1", first, second)
}

// canonicalPath normalises a path to the spelling the capability identity is
// derived from.
//
// filepath.Clean collapses duplicate separators, "." segments and trailing
// separators, so "D:\work\\scratch\" and "d:/work/scratch" converge before they
// ever reach a hash. When the path exists the handle's final name is used
// instead, which additionally resolves 8.3 short names, subst/network drives,
// junctions and the on-disk letter case. Hashing is case-insensitive so a
// rename that only changes case does not mint a second identity.
func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	abs = filepath.Clean(abs)
	final, err := finalPathName(abs)
	if err != nil || final == "" {
		// A path that cannot be opened (not yet created, or denied) still gets
		// a stable identity from its cleaned absolute spelling.
		return abs, nil
	}
	return final, nil
}

// finalPathName asks the kernel for the canonical name of an existing path by
// opening it without any data access and calling GetFinalPathNameByHandle.
func finalPathName(path string) (string, error) {
	namep, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(
		namep,
		0, // metadata only: needs no read/share rights on the data
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS, // required to open a directory
		0,
	)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)

	const maxLongPath = 32768
	buf := make([]uint16, maxLongPath)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return "", err
	}
	if n == 0 || int(n) > len(buf) {
		return "", fmt.Errorf("GetFinalPathNameByHandle(%s): unusable length %d", path, n)
	}
	return trimVolumePrefix(windows.UTF16ToString(buf[:n])), nil
}

// trimVolumePrefix strips the Win32 long-path prefix GetFinalPathNameByHandle
// returns, so the canonical form looks like an ordinary path.
func trimVolumePrefix(p string) string {
	const uncPrefix = `\\?\UNC\`
	if strings.HasPrefix(p, uncPrefix) {
		return filepath.Clean(`\\` + p[len(uncPrefix):])
	}
	const localPrefix = `\\?\`
	if strings.HasPrefix(p, localPrefix) {
		return filepath.Clean(p[len(localPrefix):])
	}
	return filepath.Clean(p)
}

// capabilitySet hands out the write identity for each provisioned path.
type capabilitySet struct {
	cache *sidCache
}

// sid returns the capability SID for a target path, minting and recording it on
// first use.
func (c *capabilitySet) sid(path string) (*windows.SID, string, error) {
	canonical, err := canonicalPath(path)
	if err != nil {
		return nil, "", err
	}
	sddl, err := c.cache.sidFor(canonical)
	if err != nil {
		return nil, "", err
	}
	sid, err := windows.StringToSid(sddl)
	if err != nil {
		return nil, "", fmt.Errorf("capability SID %s: %w", sddl, err)
	}
	return sid, canonical, nil
}

// tempSIDForever derives the (never cached) identity of a private temp
// directory. Temp identity must be scoped to the created directory: two live
// sessions each get their own, so one sandbox cannot write the other's scratch
// space even though both run at the same integrity level.
func tempSID(path string) (*windows.SID, string, error) {
	canonical, err := canonicalPath(path)
	if err != nil {
		return nil, "", err
	}
	sddl := deriveCapabilitySID(tempSIDSalt, canonical)
	sid, err := windows.StringToSid(sddl)
	if err != nil {
		return nil, "", fmt.Errorf("temp capability SID %s: %w", sddl, err)
	}
	return sid, sddl, nil
}
