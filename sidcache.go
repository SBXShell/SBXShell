package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/windows"
)

// sidCache persists the capability SID chosen for each canonical path.
//
// Derivation is already deterministic, so the cache is not required for
// correctness — but it makes the identity explicit and inspectable, keeps it
// stable if the derivation ever changes, and is the single place to look when a
// grant went to an unexpected identity. Entries are keyed by the canonical,
// lower-cased path, so every spelling of one directory reuses one SID.
//
// The file is written atomically (temp file + rename) and labeled Medium, so a
// Low-integrity sandboxed child cannot rewrite its own allowlist. A corrupt
// cache is a hard error: silently deriving fresh SIDs would abandon the ACEs
// already standing on disk and quietly re-grant a second identity.
const sidCacheVersion = 1

// fallbackSIDCacheName is the file used in the working directory when the
// machine-wide location cannot be written.
const fallbackSIDCacheName = ".sbxshell-SIDCache.json"

type sidCache struct {
	path    string
	entries map[string]string
	dirty   bool

	// protectDir marks the directory as one sbxshell created and may therefore
	// label. It is false for the working-directory fallback: relabeling the
	// user's current directory would be an unrequested, persistent change.
	protectDir bool
	// explicit records that the user named the path, which forbids falling back.
	explicit bool
	// fallbacks are further locations to try, in order, when the current one
	// cannot be written; empty for an explicit path.
	fallbacks []string
	logf      func(string, ...any)
}

type sidCacheFile struct {
	Version int               `json:"version"`
	SIDs    map[string]string `json:"sids"`
}

// defaultSIDCachePath is %ProgramData%\sbxshell\SIDCache.json: machine-wide,
// outside the user-writable tree, and already protected from Low writes once
// labeled.
func defaultSIDCachePath() string {
	base := os.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	return filepath.Join(base, "sbxshell", "SIDCache.json")
}

// sidCacheCandidates returns the locations to try, in order.
//
// An explicit -sidcache is the only candidate: if the user names a path, a
// write failure there is an error, never a silent relocation. Otherwise the
// machine-wide location is tried first and the working directory second, so a
// locked-down ProgramData does not make the tool unusable.
func sidCacheCandidates(cfg *Config) []string {
	if cfg.SidCache != "" {
		return []string{cfg.SidCache}
	}
	paths := []string{defaultSIDCachePath()}
	if wd, err := os.Getwd(); err == nil {
		fallback := filepath.Join(wd, fallbackSIDCacheName)
		if !strings.EqualFold(fallback, paths[0]) {
			paths = append(paths, fallback)
		}
	}
	return paths
}

// openSIDCacheFor opens the first usable cache location.
//
// Only *write* failures fall back: a malformed cache file is fatal wherever it
// is, because starting over would orphan the capability ACEs already on disk.
func openSIDCacheFor(cfg *Config, logf func(string, ...any)) (*sidCache, error) {
	candidates := sidCacheCandidates(cfg)
	explicit := cfg.SidCache != ""
	var lastErr error
	for i, path := range candidates {
		cache, err := openSIDCache(path)
		if err != nil {
			return nil, err
		}
		cache.protectDir = !explicit && i == 0
		cache.explicit = explicit
		cache.fallbacks = candidates[i+1:]
		cache.logf = logf
		if err := cache.ensureProtected(); err != nil {
			if explicit {
				return nil, fmt.Errorf("SID cache %s is not usable: %w", path, err)
			}
			lastErr = err
			continue
		}
		if i > 0 {
			logf("sbxshell: note: the default SID cache location is unusable (%v); using %s", lastErr, path)
		}
		return cache, nil
	}
	return nil, fmt.Errorf("no SID cache location is usable (tried %s): %w",
		strings.Join(candidates, ", "), lastErr)
}

// openSIDCache loads the cache, or prepares an empty one when the file does not
// exist yet. A missing file is normal; an unreadable or malformed one is not.
func openSIDCache(path string) (*sidCache, error) {
	c := &sidCache{path: path, entries: map[string]string{}}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		var file sidCacheFile
		if err := json.Unmarshal(data, &file); err != nil {
			return nil, fmt.Errorf("parse SID cache %s: %w (delete the file to rebuild it; existing ACL grants keep their old SIDs)", path, err)
		}
		if file.Version != 0 && file.Version != sidCacheVersion {
			return nil, fmt.Errorf("SID cache %s has version %d, want %d", path, file.Version, sidCacheVersion)
		}
		for key, sddl := range file.SIDs {
			if _, err := windows.StringToSid(sddl); err != nil {
				return nil, fmt.Errorf("SID cache %s: entry %q holds invalid SID %q: %w", path, key, sddl, err)
			}
			c.entries[strings.ToLower(key)] = sddl
		}
	case errors.Is(err, fs.ErrNotExist):
		c.dirty = true
	default:
		return nil, fmt.Errorf("read SID cache %s: %w", path, err)
	}
	return c, nil
}

// sidFor returns the SID recorded for a canonical path, deriving and recording
// one when this is the first time the path is seen.
func (c *sidCache) sidFor(canonical string) (string, error) {
	key := cacheKey(canonical)
	if sddl, ok := c.entries[key]; ok {
		return sddl, nil
	}
	sddl := deriveCapabilitySID(workspaceSIDSalt, canonical)
	c.entries[key] = sddl
	c.dirty = true
	return sddl, nil
}

// lookup returns the recorded SID for a path without creating one.
func (c *sidCache) lookup(canonical string) (string, bool) {
	sddl, ok := c.entries[cacheKey(canonical)]
	return sddl, ok
}

// cacheKey folds every spelling of one directory onto a single key.
func cacheKey(canonical string) string {
	return strings.ToLower(filepath.Clean(canonical))
}

// ensureProtected marks the cache Medium integrity so a Low-integrity sandbox
// cannot tamper with the allowlist.
func (c *sidCache) ensureProtected() error {
	return c.protectAt(c.path, c.protectDir)
}

// protectAt makes sure the cache location is writable and labels the file.
//
// The directory is always created when missing: a cache path whose parent does
// not exist is not "usable", and for an explicit -sidcache the alternative would
// be discovering that only at save time. Only a directory sbxshell owns is
// relabeled.
func (c *sidCache) protectAt(path string, protectDir bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create SID cache directory %s: %w", dir, err)
	}
	if protectDir {
		if err := applyObjectLabel(dir, true, IntegrityMedium); err != nil {
			return fmt.Errorf("label SID cache directory %s: %w", dir, err)
		}
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat SID cache %s: %w", path, err)
	}
	if err := applyObjectLabel(path, false, IntegrityMedium); err != nil {
		return fmt.Errorf("label SID cache %s: %w", path, err)
	}
	return nil
}

// save writes the cache atomically, moving to the next candidate location if the
// current one cannot be written. An explicit path never moves.
func (c *sidCache) save() error {
	paths := append([]string{c.path}, c.fallbacks...)
	var lastErr error
	for i, path := range paths {
		err := c.saveTo(path)
		if err == nil {
			if i > 0 {
				c.logf("sbxshell: warning: could not write the SID cache to %s (%v); wrote it to %s instead", c.path, lastErr, path)
				c.path, c.protectDir, c.fallbacks = path, false, nil
			}
			return nil
		}
		lastErr = err
		if c.explicit || c.logf == nil {
			return err
		}
	}
	if len(paths) > 1 {
		return fmt.Errorf("cannot write the SID cache anywhere (tried %s): %w",
			strings.Join(paths, ", "), lastErr)
	}
	return lastErr
}

// saveTo writes the cache to one location. Entries are sorted so the file is
// stable across runs and diffs cleanly.
func (c *sidCache) saveTo(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create SID cache directory %s: %w", dir, err)
	}
	if !c.dirty {
		return c.protectAt(path, c.protectDir && path == c.path)
	}

	keys := make([]string, 0, len(c.entries))
	for key := range c.entries {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	sorted := make(map[string]string, len(keys))
	for _, key := range keys {
		sorted[key] = c.entries[key]
	}
	data, err := json.MarshalIndent(sidCacheFile{Version: sidCacheVersion, SIDs: sorted}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode SID cache: %w", err)
	}
	data = append(data, '\n')

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write SID cache %s: %w", tmp, err)
	}
	// Label before the rename so the file is never briefly visible at its final
	// name with the wrong (lower) label.
	if err := applyObjectLabel(tmp, false, IntegrityMedium); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("label SID cache %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("replace SID cache %s: %w", path, err)
	}
	c.dirty = false
	return c.protectAt(path, c.protectDir && path == c.path)
}
