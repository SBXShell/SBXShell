package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/windows"
)

// restoreStats reports what a -restore run did to one SID cache file.
type restoreStats struct {
	entries   int // entries found in the cache
	cleaned   int // entries whose path (and children) were restored
	dropped   int // entries whose path no longer exists
	changed   int // objects whose DACL and/or label were rewritten
	failed    int // entries that could not be restored and were kept
	remaining int // entries left in the cache afterwards
}

// runRestore is the -restore subaction: clean every grant recorded in one SID
// cache and then remove the cleaned entries from that same cache file.
func runRestore(path string, logf func(string, ...any)) error {
	stats, err := restoreSIDCache(path, logf)
	if stats.entries > 0 {
		logf("sbxshell: restore: %d cache entry(ies): %d cleaned, %d missing, %d object(s) changed, %d failed; %d entry(ies) remain in %s",
			stats.entries, stats.cleaned, stats.dropped, stats.changed, stats.failed, stats.remaining, path)
	} else if err == nil {
		logf("sbxshell: restore: %s holds no entries; nothing to restore", path)
	}
	return err
}

// restoreSIDCache reads a SID cache file, removes each recorded capability SID
// (and the allowlist's Everyone deny) from the related path and its existing
// children, restores the Medium label, and drops every entry it cleaned from
// the cache.
//
// The entry is removed for an already-clean path too, and for a path that no
// longer exists: the cache is allowed to be stale after a partial restore, and
// such an entry has nothing left to undo. An entry whose ACL write fails stays
// in the cache so a later run can retry it; the other entries are still cleaned.
// The cache file is only rewritten when at least one entry was dropped.
func restoreSIDCache(path string, logf func(string, ...any)) (restoreStats, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	var stats restoreStats
	if _, err := os.Stat(path); err != nil {
		return stats, fmt.Errorf("restore SID cache %s: %w", path, err)
	}
	cache, err := openSIDCache(path)
	if err != nil {
		return stats, err
	}
	// The path was named explicitly: never fall back to another cache file.
	cache.explicit = true
	cache.protectDir = false
	stats.entries = len(cache.entries)

	keys := make([]string, 0, len(cache.entries))
	for key := range cache.entries {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var failed []string
	for _, key := range keys {
		sddl := cache.entries[key]
		sid, err := windows.StringToSid(sddl)
		if err != nil {
			// openSIDCache already validated every SID; be defensive anyway.
			logf("sbxshell: restore: %s: invalid cached SID %q: %v (entry kept)", key, sddl, err)
			stats.failed++
			failed = append(failed, key)
			continue
		}
		info, err := os.Stat(key)
		if errors.Is(err, fs.ErrNotExist) {
			logf("sbxshell: restore: %s no longer exists; dropping cache entry", key)
			delete(cache.entries, key)
			cache.dirty = true
			stats.dropped++
			continue
		}
		if err != nil {
			logf("sbxshell: restore: cannot stat %s: %v (entry kept)", key, err)
			stats.failed++
			failed = append(failed, key)
			continue
		}
		changed, err := restoreCapability(key, info.IsDir(), sid)
		if err != nil {
			logf("sbxshell: restore: %s: %v (entry kept)", key, err)
			stats.failed++
			failed = append(failed, key)
			continue
		}
		logf("sbxshell: restore: %s: removed %s (%d object(s) changed)", key, sddl, changed)
		stats.cleaned++
		stats.changed += changed
		delete(cache.entries, key)
		cache.dirty = true
	}
	stats.remaining = len(cache.entries)

	if cache.dirty {
		if err := cache.save(); err != nil {
			return stats, fmt.Errorf("rewrite SID cache %s: %w", path, err)
		}
	}
	if stats.failed > 0 {
		return stats, fmt.Errorf("%d of %d entry(ies) could not be restored; their cache entries were kept: %s",
			stats.failed, stats.entries, strings.Join(failed, ", "))
	}
	return stats, nil
}

// restoreCapability removes one capability identity from root and, for a
// directory, from every existing child. The walk is mandatory for both
// generations of on-disk state:
//
//   - Older sbxshell versions stamped every existing child with an explicit
//     (non-inherited) copy of the root's ACE and label. Removing the root ACE
//     does not remove those copies.
//   - Current versions write the root only and let Windows propagate the
//     inheritable ACE and label to the children. The root revoke removes those
//     inherited copies, but the walk still visits each child to catch a
//     protected child that never inherited, a stale cache entry, or a tree left
//     halfway restored.
//
// Walking every time (rather than skipping when the root looks clean) is what
// lets a cache that is stale after a partial restore converge.
//
// A failure on one object does not stop the walk: the rest of the tree is still
// cleaned, and the joined error tells the caller to keep the cache entry for a
// later retry.
func restoreCapability(root string, isDir bool, sid *windows.SID) (int, error) {
	edit := objectEdit{Path: root, IsDir: isDir, Label: IntegrityMedium, Revoke: sid}
	changed := 0
	var errs []error
	if res, err := applyObjectEdit(edit); err != nil {
		errs = append(errs, err)
	} else if res.Changed {
		changed++
	}
	if !isDir {
		return changed, errors.Join(errs...)
	}
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			errs = append(errs, walkErr)
			return nil
		}
		if path == root {
			return nil
		}
		if !d.Type().IsRegular() && !d.IsDir() {
			return nil // skip devices, symlinks and other reparse points
		}
		child := edit
		child.Path = path
		child.IsDir = d.IsDir()
		res, err := applyObjectEdit(child)
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		if res.Changed {
			changed++
		}
		return nil
	})
	if walkErr != nil {
		errs = append(errs, walkErr)
	}
	return changed, errors.Join(errs...)
}
