package main

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DACL editing for the write allowlist. Everything here goes through Win32
// security APIs (GetNamedSecurityInfo / SetEntriesInAcl / SetNamedSecurityInfo);
// no external command is ever spawned.
//
// The allowlist a provisioned directory carries is three ACEs:
//
//  1. ALLOW  <capability SID>            writeGrantMask, OI|CI
//  2. DENY   Everyone                    FILE_DELETE_CHILD, CI          (dirs only)
//  3. DENY   <capability SID>            DELETE|FILE_DELETE_CHILD, none (dir roots)
//
// (1) is the identity's power: it makes the directory writable for a token
// carrying that SID. (2) closes the ambient deletion path: Windows also
// authorizes deleting a child through the *parent's* FILE_DELETE_CHILD right,
// which the restricted-write check does not cover, so without it one sandbox
// could delete another's (or the host's) files inside a Low directory. (3) keeps
// the granted root itself from being removed by the very child it was granted
// to; it is deliberately not inheritable so children stay deletable through
// their own allow ACE.
const (
	aceTypeAllowed = 0x00
	aceTypeDenied  = 0x01
	aceTypeLabel   = 0x11

	// fileDeleteChildRight is FILE_DELETE_CHILD (delete a directory's child).
	fileDeleteChildRight = 0x00000040

	// writeGrantMask is (FILE_GENERIC_WRITE | DELETE | FILE_DELETE_CHILD) with
	// READ_CONTROL removed: the confined child may create, modify, append,
	// rename, delete and delete children, but may not touch the DACL
	// (WRITE_DAC) or the owner (WRITE_OWNER), so it cannot edit its way out of
	// the allowlist.
	writeGrantMask = 0x00110156

	// fileAllAccessRight is FILE_ALL_ACCESS, used only for the restricted
	// token's default DACL so the child can create (and later use) its own
	// objects such as the anonymous pipes behind its stdio.
	fileAllAccessRight = 0x001F01FF

	// aclHeaderSize is sizeof(ACL) without any ACEs.
	aclHeaderSize = 8

	// denyRootMask is what the root itself denies to its own capability SID.
	denyRootMask = windows.DELETE | fileDeleteChildRight
)

// objectEdit is one desired end state for one filesystem object. It is applied
// in a single SetNamedSecurityInfo call, so the label and the DACL can never
// end up half-written relative to each other.
type objectEdit struct {
	Path  string
	IsDir bool

	// Label is the integrity label to install; IntegrityNone leaves it alone.
	Label Integrity

	// Grant adds the write allowlist for this capability SID. Revoke removes
	// every ACE the allowlist consists of. At most one is set.
	Grant  *windows.SID
	Revoke *windows.SID

	// Force calls SetNamedSecurityInfo even when the object already matches the
	// desired state. On a directory that makes Windows re-impose the current
	// inheritance model on the existing children; sbxshell itself still does
	// not walk them. This is what -recursive uses for repair.
	Force bool
}

// editResult reports what an apply actually had to do.
type editResult struct {
	// Changed is true when a security descriptor write happened.
	Changed bool
	// Satisfied is true when the object already matched the desired state, so
	// no write was needed (and none happened).
	Satisfied bool
}

// applyObjectEdit installs the desired label and/or allowlist on one object and
// verifies the result. It is fail-closed: a failed write or a mismatched
// readback is an error, never a warning.
func applyObjectEdit(edit objectEdit) (editResult, error) {
	sd, err := windows.GetNamedSecurityInfo(edit.Path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		return editResult{}, fmt.Errorf("GetNamedSecurityInfo(%s): %w", edit.Path, err)
	}
	var dacl *windows.ACL
	if sd != nil {
		if d, _, err := sd.DACL(); err == nil {
			dacl = d
		}
	}
	runtime.KeepAlive(sd)

	haveLabel := false
	if edit.Label.valid() {
		haveLabel, err = labelSatisfied(sd, edit.Label, edit.IsDir)
		if err != nil {
			return editResult{}, err
		}
	}

	wantDACL := false
	switch {
	case edit.Grant != nil:
		wantDACL = edit.Force || !grantSatisfied(dacl, edit.Grant, edit.IsDir)
	case edit.Revoke != nil:
		wantDACL = edit.Force || grantPresent(dacl, edit.Revoke) || worldDenyPresent(dacl)
	}
	needLabel := edit.Label.valid() && (edit.Force || !haveLabel)

	if !wantDACL && !needLabel {
		return editResult{Satisfied: true}, nil
	}

	var newDACL *windows.ACL
	if wantDACL {
		newDACL, err = buildDACL(dacl, edit)
		if err != nil {
			return editResult{}, err
		}
		if newDACL == nil && edit.Force {
			// A forced revoke that matched nothing still needs a DACL write so
			// Windows re-imposes inheritance. Re-setting the current DACL is
			// safe when there is one; never pass nil as newDACL, because
			// DACL_SECURITY_INFORMATION with a nil ACL installs a NULL DACL.
			newDACL = dacl
		}
	}

	var labelSD *windows.SECURITY_DESCRIPTOR
	var newSACL *windows.ACL
	if needLabel {
		labelSD, newSACL, err = labelSACL(edit.Label, edit.IsDir)
		if err != nil {
			return editResult{}, err
		}
	}

	info := windows.SECURITY_INFORMATION(0)
	if newDACL != nil {
		info |= windows.DACL_SECURITY_INFORMATION
	}
	if newSACL != nil {
		info |= windows.LABEL_SECURITY_INFORMATION
	}
	if info == 0 {
		// Forced revoke with no matching ACE, no DACL to re-write, and no label
		// to install: there is nothing to send and no NULL DACL to risk.
		return editResult{Satisfied: true}, nil
	}
	if err := windows.SetNamedSecurityInfo(edit.Path, windows.SE_FILE_OBJECT, info,
		nil, nil, newDACL, newSACL); err != nil {
		return editResult{}, editError(edit, err)
	}
	// Both the label descriptor and the ACL buffers must stay alive across the
	// call; the DACL pointers reference Go-heap allocations.
	runtime.KeepAlive(labelSD)
	runtime.KeepAlive(newDACL)
	runtime.KeepAlive(sd)
	runtime.KeepAlive(newSACL)

	// Read back rather than trust the write.
	if needLabel {
		info, err := readLabel(edit.Path)
		if err != nil {
			return editResult{Changed: true}, err
		}
		if !labelInfoMatches(info, edit.Label, edit.IsDir) {
			if info.SID != edit.Label.sid() {
				return editResult{Changed: true}, fmt.Errorf("label readback for %s is %s, want %s", edit.Path, orNone(info.SID), edit.Label.sid())
			}
			return editResult{Changed: true}, fmt.Errorf("label readback for %s is %s but not inheritable (flags 0x%x), want OI|CI", edit.Path, orNone(info.SID), info.Flags)
		}
	}
	if wantDACL && edit.Grant != nil {
		after, err := readDACL(edit.Path)
		if err != nil {
			return editResult{Changed: true}, err
		}
		if !grantSatisfied(after, edit.Grant, edit.IsDir) {
			return editResult{Changed: true}, fmt.Errorf("allowlist readback for %s does not contain the capability ACE", edit.Path)
		}
		runtime.KeepAlive(after)
	}
	return editResult{Changed: true}, nil
}

// editError makes an access-denied label/ACL write actionable.
func editError(edit objectEdit, err error) error {
	hint := controlHint(err)
	what := "security descriptor"
	if edit.Grant != nil {
		what = "write allowlist"
	} else if edit.Revoke != nil {
		what = "write allowlist"
	} else if edit.Label.valid() {
		what = "integrity label"
	}
	return fmt.Errorf("cannot set %s on %s: %w%s", what, edit.Path, err, hint)
}

// readDACL returns an object's DACL, or nil when it has none.
func readDACL(path string) (*windows.ACL, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return nil, fmt.Errorf("GetNamedSecurityInfo(%s): %w", path, err)
	}
	if sd == nil {
		return nil, nil
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return nil, nil
	}
	return dacl, nil
}

// buildDACL merges the edit into the object's current DACL.
func buildDACL(old *windows.ACL, edit objectEdit) (*windows.ACL, error) {
	if edit.Grant != nil {
		world, err := everyoneSID()
		if err != nil {
			return nil, err
		}
		entries := []windows.EXPLICIT_ACCESS{
			explicitAccess(edit.Grant, windows.GRANT_ACCESS, writeGrantMask, inheritFor(edit.IsDir)),
		}
		if edit.IsDir {
			entries = append(entries,
				explicitAccess(world, windows.DENY_ACCESS, fileDeleteChildRight, windows.CONTAINER_INHERIT_ACE),
				explicitAccess(edit.Grant, windows.DENY_ACCESS, denyRootMask, 0),
			)
		}
		acl, err := windows.ACLFromEntries(entries, old)
		if err != nil {
			return nil, fmt.Errorf("SetEntriesInAcl(allowlist): %w", err)
		}
		return acl, nil
	}

	// Revoke: drop our allow ACE, our root deny, and the world deny we added.
	acl, err := dropACEs(old, func(aceType, aceFlags uint8, mask uint32, sid *windows.SID) bool {
		if aceType != aceTypeAllowed && aceType != aceTypeDenied {
			return false
		}
		if windows.EqualSid(sid, edit.Revoke) {
			// our allow ACE and our root deny both name the capability SID
			return true
		}
		if aceType == aceTypeDenied && mask&fileDeleteChildRight != 0 {
			if world, err := everyoneSID(); err == nil && windows.EqualSid(sid, world) {
				return true
			}
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	if acl == nil {
		// nothing matched: keep the existing DACL untouched
		return nil, nil
	}
	return acl, nil
}

// inheritFor is the inheritance an allow ACE needs to reach children.
func inheritFor(dir bool) uint32 {
	if dir {
		return windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	return 0
}

// explicitAccess packs one EXPLICIT_ACCESS entry naming a SID.
func explicitAccess(sid *windows.SID, mode windows.ACCESS_MODE, mask, inherit uint32) windows.EXPLICIT_ACCESS {
	return windows.EXPLICIT_ACCESS{
		AccessPermissions: windows.ACCESS_MASK(mask),
		AccessMode:        mode,
		Inheritance:       inherit,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}
}

// everyoneSID is the world SID the ambient-delete deny names.
func everyoneSID() (*windows.SID, error) {
	sid, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		return nil, fmt.Errorf("CreateWellKnownSid(Everyone): %w", err)
	}
	return sid, nil
}

// ---------------------------------------------------------------------------
// ACE inspection
// ---------------------------------------------------------------------------

// aclHeader mirrors the start of an ACL so the ACE list can be walked directly.
type aclHeader struct {
	Revision byte
	Sbz1     byte
	Size     uint16
	AceCount uint16
	Sbz2     uint16
}

// grantSatisfied reports whether the allowlist is already exactly present.
func grantSatisfied(acl *windows.ACL, sid *windows.SID, dir bool) bool {
	if acl == nil {
		return false
	}
	wantFlags := uint8(inheritFor(dir))
	allow, rootDeny := false, false
	_ = forEachACE(acl, func(aceType, aceFlags uint8, mask uint32, aceSID *windows.SID) bool {
		if aceFlags&inheritedAce != 0 {
			return true
		}
		if windows.EqualSid(aceSID, sid) {
			switch {
			case aceType == aceTypeAllowed && mask&writeGrantMask == writeGrantMask && aceFlags == wantFlags:
				allow = true
			case aceType == aceTypeDenied && mask&denyRootMask == denyRootMask && aceFlags == 0:
				rootDeny = true
			}
		}
		return true
	})
	if !allow {
		return false
	}
	if !dir {
		return true
	}
	return rootDeny && worldDenyPresent(acl)
}

// grantPresent reports whether any ACE names the capability SID.
func grantPresent(acl *windows.ACL, sid *windows.SID) bool {
	found := false
	_ = forEachACE(acl, func(aceType, aceFlags uint8, mask uint32, aceSID *windows.SID) bool {
		if aceType != aceTypeAllowed && aceType != aceTypeDenied {
			return true
		}
		if windows.EqualSid(aceSID, sid) {
			found = true
			return false
		}
		return true
	})
	return found
}

// worldDenyPresent reports whether the ambient-delete deny is installed.
func worldDenyPresent(acl *windows.ACL) bool {
	if acl == nil {
		return false
	}
	world, err := everyoneSID()
	if err != nil {
		return false
	}
	found := false
	_ = forEachACE(acl, func(aceType, aceFlags uint8, mask uint32, aceSID *windows.SID) bool {
		if aceType == aceTypeDenied && mask&fileDeleteChildRight != 0 && windows.EqualSid(aceSID, world) {
			found = true
			return false
		}
		return true
	})
	return found
}

// forEachACE walks the DACL and calls fn for every allow or deny ACE. It stops
// early when fn returns false. Malformed ACEs end the walk without an error:
// the caller only ever uses this to answer "is our ACE present?", and a
// corrupt ACL simply reads as absent (which re-applies the grant).
func forEachACE(acl *windows.ACL, fn func(aceType, aceFlags uint8, mask uint32, sid *windows.SID) bool) error {
	header := (*aclHeader)(unsafe.Pointer(acl))
	base := unsafe.Pointer(acl)
	cursor := unsafe.Add(base, aclHeaderSize)
	count := int(header.AceCount)
	for i := 0; i < count; i++ {
		aceHeader := (*windows.ACE_HEADER)(cursor)
		size := int(aceHeader.AceSize)
		if size < aclHeaderSize {
			return fmt.Errorf("malformed ACE %d (size %d)", i, size)
		}
		aceType := aceHeader.AceType
		if aceType == aceTypeAllowed || aceType == aceTypeDenied {
			mask := *(*uint32)(unsafe.Add(cursor, 4))
			sid := (*windows.SID)(unsafe.Add(cursor, 8))
			if !fn(aceType, aceHeader.AceFlags, mask, sid) {
				return nil
			}
		}
		cursor = unsafe.Add(cursor, size)
	}
	return nil
}

// dropACEs rebuilds an ACL without the ACEs the predicate matches, preserving
// the order and bytes of the rest. A nil result means nothing matched.
func dropACEs(old *windows.ACL, drop func(aceType, aceFlags uint8, mask uint32, sid *windows.SID) bool) (*windows.ACL, error) {
	if old == nil {
		return nil, nil
	}
	header := (*aclHeader)(unsafe.Pointer(old))
	base := unsafe.Pointer(old)
	cursor := unsafe.Add(base, aclHeaderSize)

	var kept []unsafe.Pointer
	total := 0
	for i := 0; i < int(header.AceCount); i++ {
		aceHeader := (*windows.ACE_HEADER)(cursor)
		size := int(aceHeader.AceSize)
		if size < aclHeaderSize {
			return nil, fmt.Errorf("malformed ACE %d while revoking (size %d)", i, size)
		}
		remove := false
		if aceHeader.AceType == aceTypeAllowed || aceHeader.AceType == aceTypeDenied {
			mask := *(*uint32)(unsafe.Add(cursor, 4))
			sid := (*windows.SID)(unsafe.Add(cursor, 8))
			remove = drop(aceHeader.AceType, aceHeader.AceFlags, mask, sid)
		}
		if !remove {
			kept = append(kept, cursor)
			total += size
		}
		cursor = unsafe.Add(cursor, size)
	}
	if len(kept) == int(header.AceCount) {
		return nil, nil // nothing to remove
	}

	buf := make([]byte, aclHeaderSize+total)
	copy(buf[:aclHeaderSize], unsafe.Slice((*byte)(base), aclHeaderSize))
	out := (*aclHeader)(unsafe.Pointer(&buf[0]))
	out.Size = uint16(len(buf))
	out.AceCount = uint16(len(kept))
	offset := aclHeaderSize
	for _, ace := range kept {
		size := int((*windows.ACE_HEADER)(ace).AceSize)
		copy(buf[offset:offset+size], unsafe.Slice((*byte)(ace), size))
		offset += size
	}
	return (*windows.ACL)(unsafe.Pointer(&buf[0])), nil
}
