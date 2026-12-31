package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	updatelib "june-golocal/internal/update"
)

const (
	updateControlHeader     = "X-June-Update-Token"
	updateTokenBytes        = 32
	updateDownloadTimeout   = 15 * time.Minute
	updateManifestTimeout   = 20 * time.Second
	updateStageFreeOverhead = 32 << 20
	// /system also holds the encrypted apps; june_reaper.sh writes there at boot.
	updateSystemFreeOverhead = 16 << 20
	updateTransactionPrefix  = "txn-"
)

type updaterConfigFile struct {
	Schema       int    `json:"schema"`
	Enabled      bool   `json:"enabled"`
	Channel      string `json:"channel"`
	ManifestURL  string `json:"manifest_url"`
	SignatureURL string `json:"signature_url"`
	PublicKey    string `json:"public_key"`
	Target       string `json:"target"`
	MinSequence  int64  `json:"min_sequence,omitempty"`
}

type updateRecord struct {
	Release         string `json:"release"`
	Channel         string `json:"channel"`
	Sequence        int64  `json:"sequence"`
	PublishedAt     string `json:"published_at"`
	Notes           string `json:"notes,omitempty"`
	ArtifactID      string `json:"artifact_id"`
	ArtifactFile    string `json:"artifact_file"`
	ArtifactSize    int64  `json:"artifact_size"`
	ArtifactSHA256  string `json:"artifact_sha256"`
	AppID           string `json:"app_id,omitempty"`
	VersionCode     int64  `json:"version_code,omitempty"`
	StagedAt        string `json:"staged_at,omitempty"`
	AppliedAt       string `json:"applied_at,omitempty"`
	ManifestSHA256  string `json:"manifest_sha256,omitempty"`
	SignatureSHA256 string `json:"signature_sha256,omitempty"`
	// Files are the parts this release replaces here; Components are the hashes
	// of everything wireless releases have put on this oven so far.
	Files      []recordFile      `json:"files,omitempty"`
	Components map[string]string `json:"components,omitempty"`
}

type UpdateRelease struct {
	Release        string `json:"release"`
	Channel        string `json:"channel"`
	Sequence       int64  `json:"sequence"`
	PublishedAt    string `json:"published_at"`
	ExpiresAt      string `json:"expires_at,omitempty"`
	Notes          string `json:"notes,omitempty"`
	ArtifactID     string `json:"artifact_id"`
	ArtifactSize   int64  `json:"artifact_size"`
	ArtifactSHA256 string `json:"artifact_sha256"`
	AppID          string `json:"app_id,omitempty"`
	VersionCode    int64  `json:"version_code,omitempty"`
	// Parts lists what this oven would download; artifact_size is their total.
	Parts        []UpdatePart `json:"parts,omitempty"`
	FailedBefore string       `json:"failed_before,omitempty"`
}

type UpdatePart struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type UpdatePending struct {
	Release        string `json:"release"`
	Channel        string `json:"channel"`
	Sequence       int64  `json:"sequence"`
	ArtifactSize   int64  `json:"artifact_size"`
	ArtifactSHA256 string `json:"artifact_sha256"`
	StagedAt       string `json:"staged_at"`
}

type UpdateStatus struct {
	Configured      bool           `json:"configured"`
	Enabled         bool           `json:"enabled"`
	Channel         string         `json:"channel,omitempty"`
	Target          string         `json:"target,omitempty"`
	State           string         `json:"state"`
	CurrentRelease  string         `json:"current_release,omitempty"`
	CurrentSequence int64          `json:"current_sequence,omitempty"`
	AppliedAt       string         `json:"applied_at,omitempty"`
	Available       *UpdateRelease `json:"available,omitempty"`
	Pending         *UpdatePending `json:"pending,omitempty"`
	LastCheckedAt   string         `json:"last_checked_at,omitempty"`
	LastError       string         `json:"last_error,omitempty"`
	Restore         *UpdateRestore `json:"restore,omitempty"`
	Trial           *UpdateTrial   `json:"trial,omitempty"`
	Failed          *UpdateFailed  `json:"failed,omitempty"`
}

type updaterOptions struct {
	ConfigPath     string
	DataDir        string
	TokenFile      string
	PersistentFile string
	SystemRoot     string // prefix for /system and /data/june/upstream-content; "" on the oven
	AppVersion     string
	AllowInsecure  bool
	SkipPlatform   bool
	TokenOverride  string
	Client         *http.Client
	Now            func() time.Time
}

type Updater struct {
	mu     sync.RWMutex
	opMu   sync.Mutex
	status UpdateStatus

	config          updaterConfigFile
	publicKey       ed25519.PublicKey
	manifestURL     string
	signatureURL    string
	dataDir         string
	transactionsDir string
	readyFile       string
	appliedFile     string
	persistentFile  string
	restoreFile     string // asks june_reaper.sh to put the previous version back
	confirmedFile   string // tells june_reaper.sh that the release on trial works
	systemRoot      string
	stateDir        string // /system/etc/june/update, written only by june_reaper.sh
	hashes          map[string]hashedFile
	tokenFile       string
	token           string
	appVersion      string
	allowHTTP       bool
	skipPlatform    bool
	client          *http.Client
	now             func() time.Time
	applied         *updateRecord
	pending         *updateRecord
}

func createUpdater(cfg *Config) *Updater {
	u, err := newUpdater(updaterOptions{
		ConfigPath:     cfg.UpdaterConfig,
		DataDir:        cfg.UpdatesDir,
		TokenFile:      cfg.UpdateTokenFile,
		PersistentFile: cfg.UpdatePersistentFile,
		AppVersion:     appVersion,
	})
	if err != nil {
		if cfg.UpdaterConfig != "" {
			logLine("[update] disabled: %v", err)
		}
		return &Updater{status: UpdateStatus{State: "disabled", LastError: err.Error(), Target: updatelib.TargetJuneOvenAndroid5}}
	}
	if u.status.Enabled {
		logLine("[update] enabled channel=%s current=%s pending=%t", u.status.Channel, u.status.CurrentRelease, u.status.Pending != nil)
	}
	return u
}

func newUpdater(opts updaterOptions) (*Updater, error) {
	if opts.AppVersion == "" {
		opts.AppVersion = appVersion
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.DataDir == "" {
		opts.DataDir = "/data/june/updates"
	}
	if opts.TokenFile == "" {
		opts.TokenFile = filepath.Join(opts.DataDir, "control-token")
	}
	if opts.PersistentFile == "" {
		opts.PersistentFile = "/system/etc/june/chef_update.json"
	}
	u := &Updater{
		dataDir:         opts.DataDir,
		transactionsDir: filepath.Join(opts.DataDir, "transactions"),
		readyFile:       filepath.Join(opts.DataDir, "ready"),
		appliedFile:     filepath.Join(opts.DataDir, "applied.json"),
		persistentFile:  opts.PersistentFile,
		restoreFile:     filepath.Join(opts.DataDir, "restore-request.json"),
		confirmedFile:   filepath.Join(opts.DataDir, "confirmed"),
		systemRoot:      opts.SystemRoot,
		stateDir:        opts.SystemRoot + "/system/etc/june/update",
		hashes:          map[string]hashedFile{},
		tokenFile:       opts.TokenFile,
		appVersion:      opts.AppVersion,
		allowHTTP:       opts.AllowInsecure,
		skipPlatform:    opts.SkipPlatform,
		now:             opts.Now,
		status: UpdateStatus{
			State:  "disabled",
			Target: updatelib.TargetJuneOvenAndroid5,
		},
	}

	raw, err := os.ReadFile(opts.ConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return u, nil
		}
		return u, fmt.Errorf("read updater config: %w", err)
	}
	u.status.Configured = true
	if err := json.Unmarshal(raw, &u.config); err != nil {
		return u, fmt.Errorf("parse updater config: %w", err)
	}
	if u.config.Schema != 1 {
		return u, fmt.Errorf("unsupported updater config schema %d", u.config.Schema)
	}
	if u.config.MinSequence < 0 {
		return u, errors.New("updater config min_sequence cannot be negative")
	}
	u.status.Channel = u.config.Channel
	if u.config.Target == "" {
		u.config.Target = updatelib.TargetJuneOvenAndroid5
	}
	u.status.Target = u.config.Target
	if !u.config.Enabled {
		u.status.Enabled = false
		u.status.State = "disabled"
		return u, nil
	}
	if err := validateRemoteURL(u.config.ManifestURL, u.allowHTTP); err != nil {
		return u, fmt.Errorf("manifest_url: %w", err)
	}
	if u.config.SignatureURL == "" {
		u.config.SignatureURL = strings.TrimRight(u.config.ManifestURL, "/") + ".sig"
	}
	if err := validateRemoteURL(u.config.SignatureURL, u.allowHTTP); err != nil {
		return u, fmt.Errorf("signature_url: %w", err)
	}
	if u.config.Target != updatelib.TargetJuneOvenAndroid5 {
		return u, fmt.Errorf("unsupported updater target %q", u.config.Target)
	}
	if !u.skipPlatform && runtime.GOARCH != "arm" {
		return u, fmt.Errorf("target %s requires an ARMv7 oven build, running %s", u.config.Target, runtime.GOARCH)
	}
	u.publicKey, err = updatelib.ParsePublicKey(u.config.PublicKey)
	if err != nil {
		return u, err
	}
	u.manifestURL = u.config.ManifestURL
	u.signatureURL = u.config.SignatureURL

	if err := os.MkdirAll(u.transactionsDir, 0o755); err != nil {
		return u, fmt.Errorf("create update directory: %w", err)
	}
	u.token, err = loadOrCreateUpdateToken(u.tokenFile, opts.TokenOverride)
	if err != nil {
		return u, err
	}
	if opts.Client != nil {
		u.client = opts.Client
	} else {
		// The oven is a static linux/arm binary, so the system cert pool is
		// empty there.  Use the embedded Mozilla-derived roots for the
		// manifest and artifact fetches.
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    embeddedRoots(),
		}
		u.client = &http.Client{
			Timeout:   updateDownloadTimeout,
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				return validateRemoteURL(req.URL.String(), u.allowHTTP)
			},
		}
	}
	u.loadRecords()
	u.status.Enabled = true
	switch {
	case u.pending != nil:
		u.status.State = "staged"
	case u.applied != nil:
		u.status.State = "up-to-date"
	default:
		u.status.State = "ready"
	}
	if u.status.CurrentSequence < u.config.MinSequence {
		u.status.CurrentSequence = u.config.MinSequence
	}
	return u, nil
}

// loadRecords must never leave the updater disabled: an oven that cannot
// update itself has to be opened. A record damaged by a power cut counts as
// missing, and the installer's min_sequence still blocks older releases.
func (u *Updater) loadRecords() {
	read := func(path string) *updateRecord {
		var r *updateRecord
		if err := readJSONFile(path, &r); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				logLine("[update] ignoring damaged record %s: %v", path, err)
			}
			return nil
		}
		return r
	}
	installed, installedPath := read(u.appliedFile), u.appliedFile
	if persistent := read(u.persistentFile); persistent != nil && (installed == nil || persistent.Sequence > installed.Sequence) {
		installed, installedPath = persistent, u.persistentFile
	}
	pending, err := u.loadPendingTransaction()
	if err != nil {
		logLine("[update] ignoring the staged update: %v", err)
		pending = nil
	}
	if request := read(u.restoreFile); request != nil {
		pending = request
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.applied, u.pending = installed, pending
	if installed != nil {
		u.status.CurrentRelease = installed.Release
		u.status.CurrentSequence = installed.Sequence
		u.status.AppliedAt = installed.AppliedAt
		if u.status.AppliedAt == "" {
			if st, err := os.Stat(installedPath); err == nil {
				u.status.AppliedAt = st.ModTime().UTC().Format(time.RFC3339)
			}
		}
	}
	if pending != nil {
		u.status.Pending = pendingUpdate(pending)
	}
}

func (u *Updater) loadPendingTransaction() (*updateRecord, error) {
	readyStat, err := os.Lstat(u.readyFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect update commit marker: %w", err)
	}
	if readyStat.Mode()&os.ModeSymlink != 0 || !readyStat.Mode().IsRegular() {
		return nil, errors.New("update commit marker is not a regular file")
	}
	ready, err := os.ReadFile(u.readyFile)
	if err != nil {
		return nil, fmt.Errorf("read update commit marker: %w", err)
	}
	name := strings.TrimSpace(string(ready))
	if !validTransactionName(name) {
		return nil, errors.New("update commit marker contains an invalid transaction name")
	}
	dir := filepath.Join(u.transactionsDir, name)
	st, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("committed update transaction: %w", err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return nil, errors.New("committed update transaction is not a regular directory")
	}
	var pending updateRecord
	if err := readJSONFile(filepath.Join(dir, "pending.json"), &pending); err != nil {
		return nil, fmt.Errorf("read committed update record: %w", err)
	}
	if len(pending.Files) == 0 {
		return nil, errors.New("committed update record lists no files")
	}
	for _, f := range pending.Files {
		c, ok := componentByID(f.ID)
		if !ok || c.File != f.File {
			return nil, fmt.Errorf("committed update has an unexpected file %q", f.File)
		}
		st, err := os.Lstat(filepath.Join(dir, f.File))
		if err != nil {
			return nil, fmt.Errorf("committed update artifact: %w", err)
		}
		if f.ID != "recipes" && (!st.Mode().IsRegular() || st.Size() != f.Size) {
			return nil, errors.New("committed update artifact is missing, unsafe, or the wrong size")
		}
	}
	pending.ArtifactFile = filepath.Join(dir, pending.Files[0].File)
	return &pending, nil
}

func validTransactionName(name string) bool {
	if !strings.HasPrefix(name, updateTransactionPrefix) || len(name) != len(updateTransactionPrefix)+32 {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(name, updateTransactionPrefix))
	return err == nil
}

func readJSONFile(path string, out any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func pendingUpdate(r *updateRecord) *UpdatePending {
	if r == nil {
		return nil
	}
	return &UpdatePending{
		Release: r.Release, Channel: r.Channel, Sequence: r.Sequence,
		ArtifactSize: r.ArtifactSize, ArtifactSHA256: r.ArtifactSHA256, StagedAt: r.StagedAt,
	}
}

func (u *Updater) Status() UpdateStatus {
	if u == nil {
		return UpdateStatus{State: "disabled", Target: updatelib.TargetJuneOvenAndroid5}
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	st := u.status
	if st.Available != nil {
		available := *st.Available
		st.Available = &available
	}
	if st.Pending != nil {
		pending := *st.Pending
		st.Pending = &pending
	}
	if st.Enabled {
		st.Restore, st.Trial, st.Failed = u.restoreOffer(), u.trial(), u.failed()
	}
	return st
}

func (u *Updater) Check(ctx context.Context) (UpdateStatus, error) {
	if u == nil || !u.Status().Enabled {
		return u.Status(), errors.New("updater is disabled")
	}
	u.opMu.Lock()
	defer u.opMu.Unlock()
	u.setChecking()
	manifest, _, _, err := u.checkLocked(ctx)
	if err != nil {
		u.setError(err)
		return u.Status(), err
	}
	needed, ok := u.offered(manifest)
	if !ok {
		u.markUpToDate()
		return u.Status(), nil
	}
	u.markAvailable(manifest, needed, u.now().UTC())
	return u.Status(), nil
}

func (u *Updater) Stage(ctx context.Context) (UpdateStatus, error) {
	if u == nil || !u.Status().Enabled {
		return u.Status(), errors.New("updater is disabled")
	}
	u.opMu.Lock()
	defer u.opMu.Unlock()
	u.setChecking()
	manifest, manifestRaw, signatureRaw, err := u.checkLocked(ctx)
	if err != nil {
		u.setError(err)
		return u.Status(), err
	}
	needed, ok := u.offered(manifest)
	if !ok {
		u.markUpToDate()
		return u.Status(), nil
	}
	ctx, cancel := context.WithTimeout(ctx, updateDownloadTimeout)
	defer cancel()
	err = u.stageRelease(manifest, manifestRaw, signatureRaw, needed, func(a updatelib.Artifact) (io.ReadCloser, error) {
		return u.openDownload(ctx, a)
	})
	if err != nil {
		u.setError(err)
		return u.Status(), err
	}
	return u.Status(), nil
}

// stageRelease turns a verified manifest into the pending boot-time update.
// open returns the bytes of one artifact, from the network or a bundle.
// Callers hold opMu.
func (u *Updater) stageRelease(m updatelib.Manifest, manifestRaw, signatureRaw []byte, needed []updatelib.Artifact, open func(updatelib.Artifact) (io.ReadCloser, error)) error {
	if t := u.trial(); t != nil && t.State == trialChecking {
		return errors.New("the oven is still checking the last update; try again in a few minutes")
	}
	manifestHash := sha256.Sum256(manifestRaw)
	signatureHash := sha256.Sum256(signatureRaw)
	record := &updateRecord{
		Release: m.Release, Channel: m.Channel, Sequence: m.Sequence,
		PublishedAt: m.PublishedAt, Notes: m.Notes, ArtifactID: joinIDs(needed),
		ManifestSHA256: hex.EncodeToString(manifestHash[:]), SignatureSHA256: hex.EncodeToString(signatureHash[:]),
		Components: map[string]string{},
	}
	u.mu.RLock()
	pending := u.pending
	if u.applied != nil {
		for id, sum := range u.applied.Components {
			record.Components[id] = sum
		}
	}
	u.mu.RUnlock()
	for _, a := range m.Artifacts {
		if c, _ := componentByID(a.ID); !c.Optional || u.installedSHA(c) != "" {
			record.Components[a.ID] = a.SHA256
		}
	}
	if len(needed) == 0 {
		// The oven has every part already, so there is nothing to restart for.
		return u.recordInstalled(record)
	}
	if pending != nil && pending.Sequence == m.Sequence && pending.ManifestSHA256 == record.ManifestSHA256 &&
		sameFiles(pending.Files, needed) && u.recordIntact(pending) {
		u.mu.Lock()
		u.status.Pending = pendingUpdate(pending)
		u.status.State = "staged"
		u.status.LastError = ""
		u.status.LastCheckedAt = u.now().UTC().Format(time.RFC3339)
		u.mu.Unlock()
		return nil
	}
	if err := u.checkSpace(needed); err != nil {
		return err
	}
	err := u.commitTransaction(record, pending, func(txnDir string) error {
		for _, a := range needed {
			r, err := open(a)
			if err != nil {
				return fmt.Errorf("%s: %w", a.ID, err)
			}
			file, err := u.stageArtifact(r, a, txnDir)
			r.Close()
			if err != nil {
				return fmt.Errorf("%s: %w", a.ID, err)
			}
			record.Files = append(record.Files, file)
			record.ArtifactSize += a.Size
		}
		if len(needed) == 1 {
			record.ArtifactSHA256, record.AppID, record.VersionCode = needed[0].SHA256, needed[0].AppID, needed[0].VersionCode
		}
		return nil
	})
	if err != nil {
		return err
	}
	now := u.now().UTC()
	available := u.releaseFromManifest(m, needed, now)
	u.mu.Lock()
	u.status.Available = available
	u.mu.Unlock()
	return nil
}

func sameFiles(files []recordFile, needed []updatelib.Artifact) bool {
	if len(files) != len(needed) {
		return false
	}
	for i, a := range needed {
		if files[i].ID != a.ID || files[i].SHA256 != a.SHA256 {
			return false
		}
	}
	return true
}

func joinIDs(artifacts []updatelib.Artifact) string {
	ids := make([]string, len(artifacts))
	for i, a := range artifacts {
		ids[i] = a.ID
	}
	return strings.Join(ids, "+")
}

func (u *Updater) recordInstalled(record *updateRecord) error {
	record.AppliedAt = u.now().UTC().Format(time.RFC3339)
	if err := writeJSONAtomic(u.appliedFile, record, 0o644); err != nil {
		return fmt.Errorf("write applied update record: %w", err)
	}
	u.mu.Lock()
	u.applied = record
	u.status.CurrentRelease, u.status.CurrentSequence, u.status.AppliedAt = record.Release, record.Sequence, record.AppliedAt
	u.mu.Unlock()
	u.markUpToDate()
	return nil
}

// commitTransaction stages a boot-time update. fill writes the verified files into the new
// transaction directory and adds them to the record; the record, the hash list and the ready
// marker follow in the order june_reaper.sh relies on. Callers hold opMu.
func (u *Updater) commitTransaction(record *updateRecord, previous *updateRecord, fill func(txnDir string) error) error {
	txnName, txnDir, err := u.createUpdateTransaction()
	if err != nil {
		return err
	}
	cleanupTxn := true
	defer func() {
		if cleanupTxn {
			_ = os.RemoveAll(txnDir)
		}
	}()
	if err := fill(txnDir); err != nil {
		return err
	}
	record.ArtifactFile = filepath.Join(u.transactionsDir, txnName, record.Files[0].File)
	record.StagedAt = u.now().UTC().Format(time.RFC3339)
	if err := writeJSONAtomic(filepath.Join(txnDir, "pending.json"), record, 0o644); err != nil {
		return fmt.Errorf("write pending update record: %w", err)
	}
	var hashes strings.Builder
	for _, f := range record.Files {
		fmt.Fprintf(&hashes, "%s  %s\n", f.SHA256, f.File)
	}
	if err := writeTextAtomic(filepath.Join(txnDir, "pending.sha256"), hashes.String(), 0o644); err != nil {
		return fmt.Errorf("write pending hash list: %w", err)
	}
	if err := syncDir(txnDir); err != nil {
		return fmt.Errorf("sync update transaction: %w", err)
	}
	finalDir := filepath.Join(u.transactionsDir, txnName)
	if err := os.Rename(txnDir, finalDir); err != nil {
		return fmt.Errorf("commit update transaction: %w", err)
	}
	cleanupTxn = false
	if err := syncDir(u.transactionsDir); err != nil {
		_ = os.RemoveAll(finalDir)
		return fmt.Errorf("sync committed update directory: %w", err)
	}
	if err := writeTextAtomic(u.readyFile, txnName+"\n", 0o644); err != nil {
		return fmt.Errorf("publish update commit marker: %w", err)
	}
	_ = os.Remove(u.restoreFile) // the newest choice wins
	u.removePreviousTransaction(previous)
	u.setPending(record)
	return nil
}

func (u *Updater) setPending(record *updateRecord) {
	u.mu.Lock()
	u.pending = record
	u.status.Pending = pendingUpdate(record)
	u.status.State = "staged"
	u.status.LastCheckedAt = u.now().UTC().Format(time.RFC3339)
	u.status.LastError = ""
	u.mu.Unlock()
}

func (u *Updater) createUpdateTransaction() (string, string, error) {
	for attempt := 0; attempt < 5; attempt++ {
		raw := make([]byte, 16)
		if _, err := rand.Read(raw); err != nil {
			return "", "", err
		}
		name := updateTransactionPrefix + hex.EncodeToString(raw)
		dir := filepath.Join(u.transactionsDir, "."+name+".tmp")
		if err := os.Mkdir(dir, 0o755); err == nil {
			if err := syncDir(u.transactionsDir); err != nil {
				_ = os.RemoveAll(dir)
				return "", "", err
			}
			return name, dir, nil
		} else if !errors.Is(err, os.ErrExist) {
			return "", "", err
		}
	}
	return "", "", errors.New("could not allocate a unique update transaction")
}

func (u *Updater) removePreviousTransaction(record *updateRecord) {
	if record == nil {
		return
	}
	name := filepath.Base(filepath.Dir(record.ArtifactFile))
	if !validTransactionName(name) {
		return
	}
	_ = os.RemoveAll(filepath.Join(u.transactionsDir, name))
}

func (u *Updater) checkLocked(ctx context.Context) (updatelib.Manifest, []byte, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, updateManifestTimeout)
	defer cancel()
	manifestRaw, err := u.fetchLimited(ctx, u.manifestURL, updatelib.MaxManifestBytes)
	if err != nil {
		return updatelib.Manifest{}, nil, nil, fmt.Errorf("fetch manifest: %w", err)
	}
	signatureEncoded, err := u.fetchLimited(ctx, u.signatureURL, updatelib.MaxSignatureBytes)
	if err != nil {
		return updatelib.Manifest{}, nil, nil, fmt.Errorf("fetch signature: %w", err)
	}
	signatureRaw, err := updatelib.DecodeSignature(signatureEncoded)
	if err != nil {
		return updatelib.Manifest{}, nil, nil, err
	}
	if err := updatelib.VerifySignature(u.publicKey, manifestRaw, signatureRaw); err != nil {
		return updatelib.Manifest{}, nil, nil, err
	}
	manifest, err := updatelib.ParseManifest(
		manifestRaw, u.config.Channel, u.config.Target, u.appVersion, u.now().UTC(),
	)
	if err != nil {
		return updatelib.Manifest{}, nil, nil, err
	}
	return manifest, manifestRaw, signatureEncoded, nil
}

func (u *Updater) fetchLimited(ctx context.Context, rawURL string, max int64) ([]byte, error) {
	if err := validateRemoteURL(rawURL, u.allowHTTP); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, application/octet-stream")
	req.Header.Set("User-Agent", "june-local-updater/"+u.appVersion)
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > max {
		return nil, fmt.Errorf("response is larger than %d bytes", max)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > max {
		return nil, fmt.Errorf("response is larger than %d bytes", max)
	}
	return body, nil
}

func (u *Updater) openDownload(ctx context.Context, artifact updatelib.Artifact) (io.ReadCloser, error) {
	downloadURL, err := updatelib.ResolveArtifactURL(u.manifestURL, artifact)
	if err != nil {
		return nil, err
	}
	if err := validateRemoteURL(downloadURL.String(), u.allowHTTP); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.android.package-archive, application/octet-stream")
	req.Header.Set("User-Agent", "june-local-updater/"+u.appVersion)
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("download HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > artifact.Size {
		resp.Body.Close()
		return nil, fmt.Errorf("artifact Content-Length %d exceeds signed size %d", resp.ContentLength, artifact.Size)
	}
	return resp.Body, nil
}

// writeVerifiedArtifact copies an artifact into destDir/name, keeping it only if it is
// exactly the signed size and SHA-256 and is the kind of file its type says.
func writeVerifiedArtifact(r io.Reader, artifact updatelib.Artifact, destDir, name string) (string, error) {
	tmp, err := os.CreateTemp(destDir, ".artifact-*.part")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	hash := sha256.New()
	limited := &io.LimitedReader{R: r, N: artifact.Size + 1}
	n, err := io.Copy(io.MultiWriter(tmp, hash), limited)
	if err != nil {
		return "", err
	}
	if n != artifact.Size {
		return "", fmt.Errorf("artifact size mismatch: got %d bytes, signed %d", n, artifact.Size)
	}
	gotHash := hex.EncodeToString(hash.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(gotHash), []byte(artifact.SHA256)) != 1 {
		return "", fmt.Errorf("artifact SHA-256 mismatch: got %s", gotHash)
	}
	if err := tmp.Chmod(0o644); err != nil {
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := updatelib.ValidateFile(artifact.Type, tmpName); err != nil {
		return "", err
	}
	stagePath := filepath.Join(destDir, name)
	if err := os.Rename(tmpName, stagePath); err != nil {
		return "", err
	}
	cleanup = false
	if err := syncDir(destDir); err != nil {
		return "", err
	}
	return stagePath, nil
}

func validateRemoteURL(raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.User != nil || u.Host == "" {
		return errors.New("URL must have a host and no embedded credentials")
	}
	if u.Scheme == "https" {
		return nil
	}
	if allowHTTP && u.Scheme == "http" {
		return nil
	}
	return errors.New("URL must use HTTPS")
}

func loadOrCreateUpdateToken(path, override string) (string, error) {
	if override != "" {
		if !validUpdateToken(override) {
			return "", errors.New("update control token must be 64 hexadecimal characters")
		}
		return override, nil
	}
	st, err := os.Lstat(path)
	if err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			return "", fmt.Errorf("update control token %s must be a regular file, not a symlink", path)
		}
		if stat, ok := st.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
			return "", fmt.Errorf("update control token %s is not owned by uid %d", path, os.Geteuid())
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return "", fmt.Errorf("protect update control token: %w", err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read update control token: %w", err)
		}
		if token := strings.TrimSpace(string(b)); validUpdateToken(token) {
			return token, nil
		}
		// A power cut can leave it empty. The oven screen's code still signs in.
		logLine("[update] %s is damaged; making a new update password", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read update control token: %w", err)
	}
	raw := make([]byte, updateTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := writeTextAtomic(path, token+"\n", 0o600); err != nil {
		return "", fmt.Errorf("create update control token: %w", err)
	}
	logLine("[update] generated control token at %s", path)
	return token, nil
}

func validUpdateToken(token string) bool {
	if len(token) != updateTokenBytes*2 {
		return false
	}
	_, err := hex.DecodeString(token)
	return err == nil
}

func writeJSONAtomic(path string, value any, mode os.FileMode) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return writeTextAtomic(path, string(b), mode)
}

func writeTextAtomic(path, text string, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (u *Updater) authorized(token string) bool {
	if u == nil || u.token == "" || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(u.token)) == 1
}

func (u *Updater) currentSequence() int64 {
	u.mu.RLock()
	defer u.mu.RUnlock()
	current := u.config.MinSequence
	if u.applied != nil && u.applied.Sequence > current {
		current = u.applied.Sequence
	}
	return current
}

func (u *Updater) setChecking() {
	u.mu.Lock()
	u.status.State = "checking"
	u.status.LastError = ""
	u.mu.Unlock()
}

func (u *Updater) setError(err error) {
	u.mu.Lock()
	u.status.State = "error"
	u.status.LastError = err.Error()
	u.status.LastCheckedAt = u.now().UTC().Format(time.RFC3339)
	u.mu.Unlock()
}

func (u *Updater) markUpToDate() {
	u.mu.Lock()
	u.status.State = "up-to-date"
	u.status.Available = nil
	u.status.LastError = ""
	u.status.LastCheckedAt = u.now().UTC().Format(time.RFC3339)
	u.mu.Unlock()
}

func (u *Updater) markAvailable(m updatelib.Manifest, needed []updatelib.Artifact, now time.Time) {
	available := u.releaseFromManifest(m, needed, now)
	u.mu.Lock()
	u.status.Available = available
	u.status.State = "update-available"
	u.status.LastError = ""
	u.status.LastCheckedAt = now.UTC().Format(time.RFC3339)
	u.mu.Unlock()
}

func (u *Updater) releaseFromManifest(m updatelib.Manifest, needed []updatelib.Artifact, now time.Time) *UpdateRelease {
	r := &UpdateRelease{
		Release: m.Release, Channel: m.Channel, Sequence: m.Sequence,
		PublishedAt: m.PublishedAt, ExpiresAt: m.ExpiresAt, Notes: m.Notes, ArtifactID: joinIDs(needed),
	}
	for _, a := range needed {
		c, _ := componentByID(a.ID)
		r.Parts = append(r.Parts, UpdatePart{ID: a.ID, Name: c.Name, Size: a.Size})
		r.ArtifactSize += a.Size
	}
	if len(needed) == 1 {
		r.ArtifactSHA256, r.AppID, r.VersionCode = needed[0].SHA256, needed[0].AppID, needed[0].VersionCode
	}
	if f := u.failed(); f != nil && f.Release == m.Release {
		r.FailedBefore = f.At
	}
	return r
}

func sameRequestOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

func (u *Updater) handleLocalUpdate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/local/update":
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "update": u.Status()})
		return
	case r.Method != http.MethodPost:
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"success": false, "error": "method not allowed"})
		return
	}
	if !sameRequestOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": "cross-origin update request refused"})
		return
	}
	if r.TLS == nil {
		writeJSON(w, http.StatusUpgradeRequired, map[string]any{
			"success": false, "error": "update controls require HTTPS; open https://<oven>/local",
		})
		return
	}
	if !u.authorized(r.Header.Get(updateControlHeader)) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "valid update control token required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), updateDownloadTimeout+updateManifestTimeout)
	defer cancel()
	var (
		status UpdateStatus
		err    error
	)
	switch r.URL.Path {
	case "/local/update/check":
		status, err = u.Check(ctx)
	case "/local/update/stage":
		status, err = u.Stage(ctx)
	case "/local/update/restore":
		status, err = u.RestoreBackup()
	case "/local/update/upload":
		status, err = u.StageFile(http.MaxBytesReader(w, r.Body, maxUploadBytes))
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"success": false, "error": err.Error(), "update": status,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "update": status})
}
