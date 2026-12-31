package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// june_reaper.sh writes stateDir/trial ("TXN STARTS") when it installs a
// release, and counts starts in it until updates/confirmed names the same TXN.

const (
	trialChecking  = "checking" // running, not confirmed yet
	trialUndoing   = "undoing"  // given up; the next start puts the old version back
	trialGaveUp    = 9          // the count june_reaper.sh writes when it gives up
	defaultSettle  = 3 * time.Minute
	healthInterval = 5 * time.Second
	maxRestarts    = 2 // an app that starts more often than this in the settle time is crashing
)

type UpdateTrial struct {
	State string `json:"state"`
	txn   string
}

type UpdateFailed struct {
	Release string `json:"release"`
	At      string `json:"at"`
}

func (u *Updater) trial() *UpdateTrial {
	b, err := os.ReadFile(filepath.Join(u.stateDir, "trial"))
	if err != nil {
		return nil
	}
	fields := strings.Fields(string(b))
	if len(fields) != 2 || !validTransactionName(fields[0]) {
		return nil
	}
	if c, err := os.ReadFile(u.confirmedFile); err == nil && strings.TrimSpace(string(c)) == fields[0] {
		return nil
	}
	starts, err := strconv.Atoi(fields[1])
	if err != nil {
		return nil
	}
	t := &UpdateTrial{State: trialChecking, txn: fields[0]}
	if starts >= trialGaveUp {
		t.State = trialUndoing
	}
	return t
}

// failed is the last release this oven undid by itself, until a release works.
func (u *Updater) failed() *UpdateFailed {
	path := filepath.Join(u.stateDir, "failed.json")
	var r updateRecord
	if err := readJSONFile(path, &r); err != nil || r.Release == "" {
		return nil
	}
	f := &UpdateFailed{Release: r.Release}
	if st, err := os.Stat(path); err == nil {
		f.At = st.ModTime().UTC().Format(time.RFC3339)
	}
	return f
}

// processIDs lists the processes whose command line starts with name.
func processIDs(name string) map[int]bool {
	ids := map[int]bool{}
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	for _, dir := range dirs {
		b, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil || !bytes.HasPrefix(b, []byte(name)) {
			continue
		}
		if id, err := strconv.Atoi(filepath.Base(dir)); err == nil {
			ids[id] = true
		}
	}
	return ids
}

// restarts counts how often a program came back with a new process.
type restarts struct {
	name  string
	last  map[int]bool
	count int
}

func (r *restarts) look() {
	now := processIDs(r.name)
	if len(now) == 0 {
		return
	}
	if r.last != nil {
		same := false
		for id := range now {
			same = same || r.last[id]
		}
		if !same {
			r.count++
		}
	}
	r.last = now
}

func (u *Updater) onTrial(id string) bool {
	u.mu.RLock()
	defer u.mu.RUnlock()
	if u.applied != nil {
		for _, f := range u.applied.Files {
			if f.ID == id {
				return true
			}
		}
	}
	return false
}

// watchTrial confirms the release on trial once the oven has been fine for the
// settle time: this server answers over TLS, it can still update itself, and
// the cooking app (and the camera helper, when that was replaced) isn't
// crashing. It says nothing when that never happens; june_reaper.sh then puts
// the old version back.
func (u *Updater) watchTrial(ctx context.Context, port int, settle time.Duration) {
	t := u.trial()
	if t == nil || t.State != trialChecking || !u.status.Enabled {
		return
	}
	logLine("[update] checking the new version for %s before keeping it", settle)
	watched := []*restarts{{name: "com.junelife.device.chef"}}
	if u.onTrial("june-camerad") {
		watched = append(watched, &restarts{name: "/system/xbin/june-camerad"})
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // our own certificate, over loopback
	}}
	interval := healthInterval
	if settle < 4*interval {
		interval = settle / 4
	}
	good := time.Now()
	for time.Since(good) < settle {
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		if err := selfCheck(ctx, client, port); err != nil {
			logLine("[update] new version check: %v", err)
			good = time.Now()
		}
		for _, w := range watched {
			w.look()
			if w.count > maxRestarts {
				logLine("[update] %s keeps restarting; starting the check again", w.name)
				w.count, good = 0, time.Now()
			}
		}
	}
	// Only while the same trial is still on: june_reaper.sh may have given up.
	if now := u.trial(); now == nil || now.State != trialChecking || now.txn != t.txn {
		return
	}
	if err := writeTextAtomic(u.confirmedFile, t.txn+"\n", 0o644); err != nil {
		logLine("[update] could not confirm the new version: %v", err)
		return
	}
	logLine("[update] the new version works; keeping it")
}

func selfCheck(ctx context.Context, client *http.Client, port int) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://127.0.0.1:%d/local/update", port), nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("the page answered " + resp.Status)
	}
	return nil
}
