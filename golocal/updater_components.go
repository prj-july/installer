package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	updatelib "june-golocal/internal/update"
)

// What a wireless release can replace, and how a bad one is undone.
//
// june-local only downloads, checks and stages. june_reaper.sh puts the files
// in place before Android starts, and keeps the ones it replaced in
// /system/etc/june/update/previous. A new release is on trial until june-local
// writes updates/confirmed (see updater_health.go). A release that is still not
// confirmed after two starts is undone at the third.

type updateComponent struct {
	ID       string
	Name     string // as install.json and /local call it
	File     string // name in the transaction; june_reaper.sh maps it to Path
	Path     string // where it is installed
	Optional bool   // replaced only on ovens that have it
}

const recipesMarker = ".june-update" // SHA-256 of the ZIP a recipes folder came from

var updateComponents = []updateComponent{
	{ID: "chef", Name: "Chef", File: "chef_cookmodes.apk", Path: "/system/priv-app/Chef/Chef.apk"},
	{ID: "june-local", Name: "june-local", File: "june-local", Path: "/system/xbin/june-local"},
	{ID: "june-camerad", Name: "june-camerad", File: "june-camerad", Path: "/system/xbin/june-camerad"},
	{ID: "recipes", Name: "Recipes", File: "upstream-content", Path: "/data/june/upstream-content"},
	// june_reaper.sh copies these three over the live apps at every start, so the
	// staged copy is the one to replace. A standard install has none of them.
	{ID: "jcm", Name: "JuneCloudMessaging", File: "jcm_nopin.apk", Path: "/system/etc/june/jcm_nopin.apk", Optional: true},
	{ID: "remotes", Name: "Remotes", File: "remotes_nopin.apk", Path: "/system/etc/june/remotes_nopin.apk", Optional: true},
	{ID: "mediacapturer", Name: "MediaCapturer", File: "mediacapturer_nopin.apk", Path: "/system/etc/june/mediacapturer_nopin.apk", Optional: true},
	{ID: "june-dns", Name: "JuneDns", File: "JuneDns.apk", Path: "/system/app/JuneDns/JuneDns.apk", Optional: true},
	{ID: "june-light", Name: "OvenLight", File: "JuneLight.apk", Path: "/system/app/JuneLight/JuneLight.apk", Optional: true},
}

func componentByID(id string) (updateComponent, bool) {
	for _, c := range updateComponents {
		if c.ID == id {
			return c, true
		}
	}
	return updateComponent{}, false
}

// recordFile is one file of a staged or applied release.
type recordFile struct {
	ID     string `json:"id"`
	File   string `json:"file"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type hashedFile struct {
	size  int64
	mtime int64
	sum   string
}

// installedSHA returns the hash of what the oven has now, "" when it has none.
// Chef is 240 MB, so an unchanged file is hashed once.
func (u *Updater) installedSHA(c updateComponent) string {
	path := u.systemRoot + c.Path
	if c.ID == "recipes" {
		b, err := os.ReadFile(filepath.Join(path, recipesMarker))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	u.mu.RLock()
	known, ok := u.hashes[path]
	u.mu.RUnlock()
	if ok && known.size == st.Size() && known.mtime == st.ModTime().UnixNano() {
		return known.sum
	}
	sum, err := sha256File(path)
	if err != nil {
		return ""
	}
	u.mu.Lock()
	u.hashes[path] = hashedFile{size: st.Size(), mtime: st.ModTime().UnixNano(), sum: sum}
	u.mu.Unlock()
	return sum
}

// neededArtifacts leaves out what the oven already has, so a small fix is a
// small download, and optional apps that this oven doesn't use.
func (u *Updater) neededArtifacts(m updatelib.Manifest) []updatelib.Artifact {
	var needed []updatelib.Artifact
	for _, a := range m.Artifacts {
		c, ok := componentByID(a.ID)
		if !ok {
			continue
		}
		have := u.installedSHA(c)
		if have == a.SHA256 || (have == "" && c.Optional) {
			continue
		}
		needed = append(needed, a)
	}
	return needed
}

// offered decides whether a signed release is for this oven: a newer one, or
// the installed one again when part of it is gone (a factory reset wipes /data).
func (u *Updater) offered(m updatelib.Manifest) ([]updatelib.Artifact, bool) {
	current := u.currentSequence()
	if m.Sequence < current {
		return nil, false
	}
	needed := u.neededArtifacts(m)
	if m.Sequence > current {
		return needed, true
	}
	u.mu.RLock()
	applied := u.applied
	u.mu.RUnlock()
	repair := applied != nil && applied.Release == m.Release && applied.Sequence == m.Sequence &&
		applied.ArtifactID != restoreArtifactID && len(applied.Components) > 0
	return needed, repair && len(needed) > 0
}

// checkSpace makes sure the oven can hold the release and the copies that
// undo it, both on /data and on /system.
func (u *Updater) checkSpace(needed []updatelib.Artifact) error {
	var data, system int64
	for _, a := range needed {
		data += a.Size
		switch a.ID {
		case "chef":
			data += a.Size   // june_reaper.sh keeps the old app on /data
			system += a.Size // and writes the new one beside it
		case "recipes":
		default:
			system += 2 * a.Size
		}
	}
	if err := requireFree(u.transactionsDir, data+updateStageFreeOverhead); err != nil {
		return err
	}
	if system == 0 {
		return nil
	}
	return requireFree(u.systemRoot+"/system", system+updateSystemFreeOverhead)
}

func requireFree(dir string, need int64) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return fmt.Errorf("check update free space: %w", err)
	}
	available := int64(st.Bavail) * int64(st.Bsize)
	if available < need {
		return fmt.Errorf("not enough free space for this update on %s: need %d MiB, have %d MiB", dir, need>>20, available>>20)
	}
	return nil
}

// stageArtifact writes one verified artifact into a transaction directory.
func (u *Updater) stageArtifact(r io.Reader, a updatelib.Artifact, dir string) (recordFile, error) {
	c, ok := componentByID(a.ID)
	if !ok {
		return recordFile{}, errors.New("unsupported artifact")
	}
	rec := recordFile{ID: a.ID, File: c.File, Size: a.Size, SHA256: a.SHA256}
	if a.ID != "recipes" {
		_, err := writeVerifiedArtifact(r, a, dir, c.File)
		return rec, err
	}
	zipPath, err := writeVerifiedArtifact(r, a, dir, "recipes.zip")
	if err != nil {
		return rec, err
	}
	content := filepath.Join(dir, c.File)
	err = updatelib.ExtractContent(zipPath, content, func(size int64) error {
		return requireFree(dir, size+updateStageFreeOverhead)
	})
	if err != nil {
		return rec, err
	}
	if err := os.Remove(zipPath); err != nil {
		return rec, err
	}
	syscall.Sync() // thousands of small files; one flush before the marker says they are complete
	return rec, writeTextAtomic(filepath.Join(content, recipesMarker), a.SHA256+"\n", 0o644)
}

// recordIntact re-reads a staged release. The boot script refuses a damaged
// one, so without this it would stay "restart to finish" forever.
func (u *Updater) recordIntact(r *updateRecord) bool {
	if r == nil || len(r.Files) == 0 {
		return false
	}
	dir := filepath.Dir(r.ArtifactFile)
	for _, f := range r.Files {
		if f.ID == "recipes" {
			b, err := os.ReadFile(filepath.Join(dir, f.File, recipesMarker))
			if err != nil || strings.TrimSpace(string(b)) != f.SHA256 {
				return false
			}
			continue
		}
		if sum, err := sha256File(filepath.Join(dir, f.File)); err != nil || sum != f.SHA256 {
			return false
		}
	}
	return true
}

// ExpectedComponents maps component names to the hashes the last wireless
// update left, which replace the installer's in the status page's check.
func (u *Updater) ExpectedComponents() map[string]string {
	out := map[string]string{}
	if u == nil {
		return out
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	if u.applied != nil {
		for id, sum := range u.applied.Components {
			if c, ok := componentByID(id); ok {
				out[c.Name] = sum
			}
		}
	}
	return out
}
