package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"time"

	updatelib "june-golocal/internal/update"
)

// Two more changes from /local, both behind the same HTTPS + update password checks as
// check/stage and both put in place by june_reaper.sh at the next start:
//
//   POST /local/update/upload   body: a signed bundle ZIP (manifest.json, manifest.sig and the
//                               artifacts the manifest names). Verified exactly like a download.
//   POST /local/update/restore  asks for everything the last update replaced
//                               (/system/etc/june/update/previous) to be put back.
//
// A restore keeps the current release sequence, so going back never re-opens older signed
// releases: the next update has to be newer than the one that was undone.

const (
	restoreArtifactID = "chef-restore"
	// One upload holds the largest app, the recipes and the small programs.
	maxUploadBytes = 2 * updatelib.MaxArtifactBytes
)

// UpdateRestore describes the version /local can go back to.
type UpdateRestore struct {
	Undoes string `json:"undoes"`
}

// restoreOffer is non-nil only when a wireless update was applied and june_reaper.sh still has
// what it replaced. It throws that away after a restore, so a restore is not offered twice.
func (u *Updater) restoreOffer() *UpdateRestore {
	var undoes updateRecord
	if _, err := os.Stat(filepath.Join(u.stateDir, "previous", "complete")); err != nil {
		return nil
	}
	if err := readJSONFile(filepath.Join(u.stateDir, "previous", "new.json"), &undoes); err != nil || undoes.Release == "" {
		return nil
	}
	return &UpdateRestore{Undoes: undoes.Release}
}

func (u *Updater) RestoreBackup() (UpdateStatus, error) {
	if u == nil || !u.Status().Enabled {
		return u.Status(), errors.New("updater is disabled")
	}
	u.opMu.Lock()
	defer u.opMu.Unlock()
	offer := u.restoreOffer()
	if offer == nil {
		return u.Status(), errors.New("there is no earlier version on this oven to go back to")
	}
	u.mu.RLock()
	applied, pending := u.applied, u.pending
	u.mu.RUnlock()
	if pending != nil && pending.ArtifactID == restoreArtifactID {
		return u.Status(), nil
	}
	record := &updateRecord{
		Release: "Back to the version before " + offer.Undoes, Sequence: u.currentSequence(),
		Channel: u.config.Channel, PublishedAt: u.now().UTC().Format(time.RFC3339),
		Notes:      "Restored from this oven's own copy, kept when " + offer.Undoes + " was installed.",
		ArtifactID: restoreArtifactID, StagedAt: u.now().UTC().Format(time.RFC3339),
	}
	if applied != nil && applied.Sequence > record.Sequence {
		record.Sequence = applied.Sequence
	}
	var before updateRecord
	if err := readJSONFile(filepath.Join(u.stateDir, "previous", "applied.json"), &before); err == nil {
		record.Components = before.Components
	}
	// The request replaces a staged update, so drop that one's marker first.
	if err := os.Remove(u.readyFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return u.Status(), err
	}
	if err := writeJSONAtomic(u.restoreFile, record, 0o644); err != nil {
		u.setError(fmt.Errorf("restore: %w", err))
		return u.Status(), err
	}
	u.removePreviousTransaction(pending)
	u.setPending(record)
	logLine("[update] restore requested: back to the version before %s", offer.Undoes)
	return u.Status(), nil
}

// StageFile stages a signed bundle uploaded from /local. The bundle is the publisher's
// repository directory zipped (june-update-publisher bundle), optionally inside one folder.
func (u *Updater) StageFile(body io.Reader) (UpdateStatus, error) {
	if u == nil || !u.Status().Enabled {
		return u.Status(), errors.New("updater is disabled")
	}
	u.opMu.Lock()
	defer u.opMu.Unlock()
	u.setChecking()
	fail := func(err error) (UpdateStatus, error) {
		u.setError(err)
		return u.Status(), err
	}
	if err := requireFree(u.transactionsDir, updateStageFreeOverhead); err != nil {
		return fail(err)
	}
	tmp, err := os.CreateTemp(u.transactionsDir, ".upload-*.zip")
	if err != nil {
		return fail(err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	_, err = io.Copy(tmp, body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fail(fmt.Errorf("upload: %w", err))
	}
	zr, err := zip.OpenReader(tmpName)
	if err != nil {
		return fail(errors.New("that file is not an update bundle (a .zip from Project July)"))
	}
	defer zr.Close()

	files := map[string]*zip.File{}
	var manifestFile *zip.File
	for _, f := range zr.File {
		files[f.Name] = f
		if path.Base(f.Name) == "manifest.json" && (manifestFile == nil || len(f.Name) < len(manifestFile.Name)) {
			manifestFile = f
		}
	}
	if manifestFile == nil {
		return fail(errors.New("the bundle has no manifest.json"))
	}
	dir := path.Dir(manifestFile.Name)
	inBundle := func(name string) string {
		if dir == "." {
			return name
		}
		return dir + "/" + name
	}
	sigFile := files[inBundle("manifest.sig")]
	if sigFile == nil {
		return fail(errors.New("the bundle has no manifest.sig next to manifest.json"))
	}
	manifestRaw, err := readZipLimited(manifestFile, updatelib.MaxManifestBytes)
	if err != nil {
		return fail(err)
	}
	signatureEncoded, err := readZipLimited(sigFile, updatelib.MaxSignatureBytes)
	if err != nil {
		return fail(err)
	}
	signatureRaw, err := updatelib.DecodeSignature(signatureEncoded)
	if err != nil {
		return fail(err)
	}
	if err := updatelib.VerifySignature(u.publicKey, manifestRaw, signatureRaw); err != nil {
		return fail(errors.New("the bundle's signature is not from Project July's release key"))
	}
	manifest, err := updatelib.ParseManifest(manifestRaw, u.config.Channel, u.config.Target, u.appVersion, u.now().UTC())
	if err != nil {
		return fail(err)
	}
	if manifest.Sequence <= u.currentSequence() {
		return fail(fmt.Errorf("%s is not newer than what this oven has; it never goes back to an older release", manifest.Release))
	}
	needed := u.neededArtifacts(manifest)
	for _, a := range needed {
		if files[inBundle(a.File)] == nil {
			return fail(fmt.Errorf("the bundle is missing %s", a.File))
		}
	}
	err = u.stageRelease(manifest, manifestRaw, signatureEncoded, needed, func(a updatelib.Artifact) (io.ReadCloser, error) {
		return files[inBundle(a.File)].Open()
	})
	if err != nil {
		return fail(err)
	}
	logLine("[update] staged %s from an uploaded bundle", manifest.Release)
	return u.Status(), nil
}

func readZipLimited(f *zip.File, max int64) ([]byte, error) {
	if f.UncompressedSize64 > uint64(max) {
		return nil, fmt.Errorf("%s is too large", f.Name)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s is too large", f.Name)
	}
	return b, nil
}
