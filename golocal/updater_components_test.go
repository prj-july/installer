package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	updatelib "june-golocal/internal/update"
)

// testProgram is the smallest file the updater takes for an oven program.
func testProgram(name string) []byte {
	h := make([]byte, 52)
	copy(h, "\x7fELF\x01\x01\x01")
	binary.LittleEndian.PutUint16(h[16:], 2)  // ET_EXEC
	binary.LittleEndian.PutUint16(h[18:], 40) // EM_ARM
	binary.LittleEndian.PutUint32(h[20:], 1)
	binary.LittleEndian.PutUint16(h[40:], 52)
	binary.LittleEndian.PutUint16(h[42:], 32)
	binary.LittleEndian.PutUint16(h[46:], 40)
	return append(h, name...)
}

func testZip(t *testing.T, files ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("content of " + name))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type partsServer struct {
	files map[string][]byte
	gets  []string
}

func (s *partsServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, ok := s.files[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/artifacts/") {
		s.gets = append(s.gets, strings.TrimPrefix(r.URL.Path, "/artifacts/"))
	}
	_, _ = w.Write(b)
}

func (s *partsServer) publish(t *testing.T, priv ed25519.PrivateKey, sequence int64, parts map[string][]byte) {
	t.Helper()
	m := updatelib.Manifest{
		Schema: 1, Channel: "stable", Release: "r" + time.Unix(sequence, 0).UTC().Format("150405"), Sequence: sequence,
		PublishedAt: "2026-10-24T12:00:00Z",
	}
	s.files, s.gets = map[string][]byte{}, nil
	for _, c := range updateComponents { // a fixed order
		b, ok := parts[c.ID]
		if !ok {
			continue
		}
		sum := sha256.Sum256(b)
		m.Artifacts = append(m.Artifacts, updatelib.Artifact{
			ID: c.ID, Type: updatelib.ArtifactTypes[c.ID], File: "artifacts/" + c.ID, Size: int64(len(b)),
			SHA256: hex.EncodeToString(sum[:]), Target: updatelib.TargetJuneOvenAndroid5,
		})
		s.files["/artifacts/"+c.ID] = b
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	s.files["/manifest.json"] = raw
	s.files["/manifest.json.sig"] = updatelib.EncodeSignature(ed25519.Sign(priv, raw))
}

func putInstalled(t *testing.T, u *Updater, id string, b []byte) {
	t.Helper()
	c, _ := componentByID(id)
	path := u.systemRoot + c.Path
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseWithEveryPart(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &partsServer{}
	srv := httptest.NewServer(fixture)
	defer srv.Close()
	u := newTestUpdater(t, srv.URL, publicKeyFor(t, priv))
	chef, jcm := testAPK(t), testZip(t, "AndroidManifest.xml", "classes.dex", "jcm")
	putInstalled(t, u, "chef", chef)
	putInstalled(t, u, "june-local", testProgram("old"))
	putInstalled(t, u, "june-camerad", testProgram("old camera"))
	putInstalled(t, u, "jcm", testAPK(t))
	fixture.publish(t, priv, 100, map[string][]byte{
		"chef": chef, "june-local": testProgram("new"), "june-camerad": testProgram("new camera"),
		"recipes": testZip(t, "catalog.json", "programs/toast.jcpb"), "jcm": jcm, "remotes": jcm,
	})
	st, err := u.Stage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Chef is the same, and this oven has no patched Remotes app.
	if got := strings.Join(fixture.gets, " "); got != "june-local june-camerad recipes jcm" {
		t.Fatalf("downloaded %q", got)
	}
	if st.State != "staged" || len(st.Available.Parts) != 4 {
		t.Fatalf("unexpected status: %+v", st)
	}
	dir := filepath.Dir(u.pending.ArtifactFile)
	if b, err := os.ReadFile(filepath.Join(dir, "upstream-content/programs/toast.jcpb")); err != nil || string(b) != "content of programs/toast.jcpb" {
		t.Fatalf("recipes were not unpacked: %q %v", b, err)
	}
	if n := strings.Count(readText(t, filepath.Join(dir, "pending.sha256")), "\n"); n != 4 {
		t.Fatalf("hash list has %d lines, want 4", n)
	}
	if _, listed := u.pending.Components["remotes"]; listed || u.pending.Components["chef"] == "" {
		t.Fatalf("components = %v", u.pending.Components)
	}
	if u = reopenTestUpdater(t, u, publicKeyFor(t, priv)); u.Status().Pending == nil {
		t.Fatal("staged release was lost by a restart of june-local")
	}

	// Installed, then a factory reset takes the recipes: the same release is offered to repair it.
	for id, b := range map[string][]byte{"june-local": testProgram("new"), "june-camerad": testProgram("new camera"), "jcm": jcm} {
		putInstalled(t, u, id, b)
	}
	applyPending(t, u)
	u = reopenTestUpdater(t, u, publicKeyFor(t, priv))
	if st, err = u.Check(context.Background()); err != nil || st.State != "update-available" || len(st.Available.Parts) != 1 || st.Available.Parts[0].ID != "recipes" {
		t.Fatalf("missing recipes were not offered: %+v %v", st, err)
	}
	if got := u.ExpectedComponents()["june-camerad"]; got == "" {
		t.Fatal("the status page would call the updated camera helper unexpected")
	}

	// A newer release this oven already has every part of needs no restart.
	fixture.publish(t, priv, 101, map[string][]byte{"june-local": testProgram("new")})
	if st, err = u.Stage(context.Background()); err != nil || st.State != "up-to-date" || st.CurrentSequence != 101 || st.Pending != nil {
		t.Fatalf("nothing to do, but: %+v %v", st, err)
	}
}

func TestPartsOfTheWrongKindAreRefused(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &partsServer{}
	srv := httptest.NewServer(fixture)
	defer srv.Close()
	pcBuild := testProgram("pc")
	binary.LittleEndian.PutUint16(pcBuild[18:], 3) // EM_386
	for name, tc := range map[string]struct {
		id   string
		body []byte
		want string
	}{
		"program for a PC":      {"june-local", pcBuild, "32-bit ARM"},
		"app as a program":      {"june-camerad", testAPK(t), "not a program"},
		"recipes as an app":     {"chef", testZip(t, "catalog.json"), "missing AndroidManifest.xml"},
		"recipes, no catalog":   {"recipes", testZip(t, "programs/toast.jcpb"), "no catalog.json"},
		"recipes outside /data": {"recipes", testZip(t, "catalog.json", "../../system/xbin/june-local"), "unsafe entry"},
	} {
		u := newTestUpdater(t, srv.URL, publicKeyFor(t, priv))
		fixture.publish(t, priv, 100, map[string][]byte{tc.id: tc.body})
		if _, err := u.Stage(context.Background()); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
		if _, err := os.Stat(u.readyFile); err == nil {
			t.Errorf("%s: left a ready marker", name)
		}
	}
}

func TestTrialIsConfirmedOnlyWhenTheOvenWorks(t *testing.T) {
	fixture, priv := signedUpdate(t, nil, false)
	srv := httptest.NewServer(fixture)
	defer srv.Close()
	u := newTestUpdater(t, srv.URL, publicKeyFor(t, priv))
	txn := "txn-" + strings.Repeat("a", 32)
	trial := filepath.Join(u.stateDir, "trial")
	set := func(starts string) {
		if err := writeTextAtomic(trial, txn+" "+starts+"\n", 0o644); err != nil {
			t.Fatal(err)
		}
	}
	page := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	port := page.Listener.Addr().(interface{ String() string }).String()
	port = port[strings.LastIndex(port, ":")+1:]
	n := 0
	for _, c := range port {
		n = n*10 + int(c-'0')
	}

	set("1")
	if _, err := u.Stage(context.Background()); err == nil || !strings.Contains(err.Error(), "still checking") {
		t.Fatalf("a second update was accepted during a trial: %v", err)
	}
	set("9") // june_reaper.sh gave up
	u.watchTrial(context.Background(), n, 40*time.Millisecond)
	if st := u.Status(); st.Trial == nil || st.Trial.State != trialUndoing {
		t.Fatalf("a version that was given up is not being undone: %+v", st.Trial)
	}
	set("2")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	u.watchTrial(ctx, 1, 40*time.Millisecond) // nothing answers there
	if u.Status().Trial == nil {
		t.Fatal("confirmed a version whose page does not answer")
	}
	u.watchTrial(context.Background(), n, 40*time.Millisecond)
	if st := u.Status(); st.Trial != nil || strings.TrimSpace(readText(t, u.confirmedFile)) != txn {
		t.Fatalf("a working version was not confirmed: %+v", st.Trial)
	}
}

func TestRestartsCountsNewProcesses(t *testing.T) {
	name := "june-test-" + strings.Repeat("x", 8) + filepath.Base(t.TempDir())
	run := func() *exec.Cmd {
		c := exec.Command("sleep", "60")
		c.Args[0] = name
		if err := c.Start(); err != nil {
			t.Skip(err)
		}
		time.Sleep(20 * time.Millisecond)
		return c
	}
	w := &restarts{name: name}
	w.look() // not running yet is not a crash
	for i := 0; i < 3; i++ {
		c := run()
		w.look()
		w.look()
		_ = c.Process.Kill()
		_ = c.Wait()
		w.look()
	}
	if w.count != 2 {
		t.Fatalf("three processes in a row counted as %d restarts, want 2", w.count)
	}
}
