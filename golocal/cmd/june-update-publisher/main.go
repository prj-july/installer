// june-update-publisher creates the Ed25519 keys and signed repository used by
// June Local's pull updater. The release private key is never copied into the
// installer or oven image.
package main

import (
	"archive/zip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	updatelib "june-golocal/internal/update"
)

const usage = `usage:
  june-update-publisher keygen -private KEY.pem -public KEY.txt
  june-update-publisher verify -public-key KEY.txt -manifest manifest.json -signature manifest.sig
  june-update-publisher publish -private-key KEY.pem -out DIR \
    -release ID -sequence N -artifact chef=Chef.apk [options]
  june-update-publisher bundle -repo DIR -out RELEASE.zip
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "keygen":
		err = keygen(os.Args[2:])
	case "verify":
		err = verify(os.Args[2:])
	case "publish":
		err = publish(os.Args[2:])
	case "bundle":
		err = bundle(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func verify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	publicPath := fs.String("public-key", "", "Ed25519 public key file (base64)")
	manifestPath := fs.String("manifest", "", "signed manifest.json")
	signaturePath := fs.String("signature", "", "base64 manifest.sig")
	channel := fs.String("channel", "", "expected channel (optional)")
	target := fs.String("target", "", "expected target (optional)")
	appVersion := fs.String("app-version", "", "client version for min-app-version checks")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *publicPath == "" || *manifestPath == "" || *signaturePath == "" {
		return errors.New("-public-key, -manifest and -signature are required")
	}
	pubText, err := os.ReadFile(*publicPath)
	if err != nil {
		return err
	}
	pub, err := updatelib.ParsePublicKey(string(pubText))
	if err != nil {
		return err
	}
	manifestBytes, err := os.ReadFile(*manifestPath)
	if err != nil {
		return err
	}
	signatureBytes, err := os.ReadFile(*signaturePath)
	if err != nil {
		return err
	}
	sig, err := updatelib.DecodeSignature(signatureBytes)
	if err != nil {
		return err
	}
	if err := updatelib.VerifySignature(pub, manifestBytes, sig); err != nil {
		return err
	}
	m, err := updatelib.ParseManifest(manifestBytes, *channel, *target, *appVersion, time.Now().UTC())
	if err != nil {
		return err
	}
	fmt.Printf("verified %s sequence=%d channel=%s artifacts=%d\n", m.Release, m.Sequence, m.Channel, len(m.Artifacts))
	return nil
}

func keygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	privatePath := fs.String("private", "", "output Ed25519 private key (PKCS#8 PEM)")
	publicPath := fs.String("public", "", "output Ed25519 public key (base64)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *privatePath == "" || *publicPath == "" {
		return errors.New("both -private and -public are required")
	}
	pub, priv, err := updatelib.GenerateSigningKey()
	if err != nil {
		return err
	}
	pemBytes, err := updatelib.MarshalPrivateKey(priv)
	if err != nil {
		return err
	}
	if err := writeExclusive(*privatePath, pemBytes, 0o600); err != nil {
		return err
	}
	if err := writeExclusive(*publicPath, []byte(updatelib.EncodePublicKey(pub)+"\n"), 0o644); err != nil {
		return err
	}
	fmt.Printf("private key: %s (mode 0600, keep offline)\n", *privatePath)
	fmt.Printf("public key:  %s\n", *publicPath)
	fmt.Printf("public value: %s\n", updatelib.EncodePublicKey(pub))
	return nil
}

type artifactFlags []string

func (a *artifactFlags) String() string { return strings.Join(*a, ",") }
func (a *artifactFlags) Set(v string) error {
	*a = append(*a, v)
	return nil
}

func publish(args []string) error {
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	privatePath := fs.String("private-key", "", "release Ed25519 private key")
	outDir := fs.String("out", "dist", "repository output directory")
	release := fs.String("release", "", "human-readable release id")
	channel := fs.String("channel", "stable", "release channel")
	sequence := fs.Int64("sequence", 0, "monotonically increasing release sequence")
	publishedAt := fs.String("published-at", time.Now().UTC().Format(time.RFC3339), "RFC3339 publication time")
	expiresAt := fs.String("expires-at", "", "optional RFC3339 expiry")
	minAppVersion := fs.String("min-app-version", "", "minimum june-local version")
	target := fs.String("target", updatelib.TargetJuneOvenAndroid5, "artifact target")
	notes := fs.String("notes", "", "release notes")
	notesFile := fs.String("notes-file", "", "read release notes from this file")
	appID := fs.String("app-id", "com.junelife.device.chef", "Android package id")
	versionCode := fs.Int64("version-code", 0, "Android version code")
	copyArtifacts := fs.Bool("copy", true, "copy artifacts into DIR/artifacts")
	allowReplace := fs.Bool("allow-replace", false, "allow a local manifest with an equal or newer sequence to be replaced")
	var artifacts artifactFlags
	fs.Var(&artifacts, "artifact", "artifact in id=path form, repeatable (chef=Chef.apk june-local=june-local-linux-armv7 recipes=upstream-content)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *privatePath == "" || *outDir == "" || *release == "" || *sequence <= 0 || len(artifacts) == 0 {
		return errors.New("-private-key, -out, -release, -sequence and at least one -artifact are required")
	}
	priv, err := updatelib.LoadPrivateKey(*privatePath)
	if err != nil {
		return fmt.Errorf("load private key: %w", err)
	}
	if *notesFile != "" {
		b, err := os.ReadFile(*notesFile)
		if err != nil {
			return err
		}
		*notes = string(b)
	}
	if err := os.MkdirAll(filepath.Join(*outDir, "artifacts"), 0o755); err != nil {
		return err
	}

	m := updatelib.Manifest{
		Schema: updatelib.ManifestSchema, Channel: *channel, Release: *release,
		Sequence: *sequence, PublishedAt: *publishedAt, ExpiresAt: *expiresAt,
		MinAppVersion: *minAppVersion, Notes: *notes,
	}
	for _, spec := range artifacts {
		id, source, ok := strings.Cut(spec, "=")
		if !ok || id == "" || source == "" {
			return fmt.Errorf("artifact %q must be id=path", spec)
		}
		kind, ok := updatelib.ArtifactTypes[id]
		if !ok {
			return fmt.Errorf("unsupported artifact id %q (known: %s)", id, knownArtifacts())
		}
		if info, err := os.Stat(source); err == nil && info.IsDir() && kind == updatelib.TypeContent {
			zipped := filepath.Join(*outDir, "artifacts", id+"-"+strconv.FormatInt(*sequence, 10)+".zip")
			if err := zipDir(source, zipped); err != nil {
				return fmt.Errorf("zip %s: %w", source, err)
			}
			source = zipped
		}
		info, err := os.Stat(source)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("artifact %s is not a regular file", source)
		}
		if err := updatelib.ValidateFile(kind, source); err != nil {
			return fmt.Errorf("%s: %w", source, err)
		}
		hash, err := fileSHA256(source)
		if err != nil {
			return err
		}
		name := filepath.Base(source)
		if kind == updatelib.TypeBinary && *copyArtifacts {
			// Every build has the same file name. The server must not hand out
			// one release's program with another's manifest.
			name += "-" + strconv.FormatInt(*sequence, 10)
		}
		relative := "artifacts/" + name
		if !updatelib.SafeRelativePath(relative) {
			return fmt.Errorf("unsafe artifact filename %q", name)
		}
		a := updatelib.Artifact{
			ID: id, Type: kind, File: relative, Size: info.Size(), SHA256: hash, Target: *target,
		}
		if id == "chef" {
			a.AppID, a.VersionCode = *appID, *versionCode
		}
		m.Artifacts = append(m.Artifacts, a)
		if dest := filepath.Join(*outDir, filepath.FromSlash(relative)); *copyArtifacts && source != dest {
			if err := copyAtomic(source, dest, 0o644); err != nil {
				return err
			}
		}
	}
	if err := updatelib.ValidateManifest(&m, *channel, *target, "", time.Now().UTC()); err != nil {
		return err
	}
	if existingPath := filepath.Join(*outDir, "manifest.json"); !*allowReplace {
		if existingBytes, err := os.ReadFile(existingPath); err == nil {
			var existing updatelib.Manifest
			if err := json.Unmarshal(existingBytes, &existing); err != nil {
				return fmt.Errorf("existing local manifest: %w", err)
			}
			if m.Sequence <= existing.Sequence {
				return fmt.Errorf("release sequence %d is not newer than local sequence %d; use -allow-replace only for a deliberate correction", m.Sequence, existing.Sequence)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	manifestBytes, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	manifestBytes = append(manifestBytes, '\n')
	signature := ed25519.Sign(priv, manifestBytes)
	if err := updatelib.VerifySignature(priv.Public().(ed25519.PublicKey), manifestBytes, signature); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(*outDir, "manifest.json"), manifestBytes, 0o644); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(*outDir, "manifest.sig"), updatelib.EncodeSignature(signature), 0o644); err != nil {
		return err
	}
	fmt.Printf("published %s sequence=%d channel=%s to %s\n", m.Release, m.Sequence, m.Channel, *outDir)
	for _, a := range m.Artifacts {
		fmt.Printf("  %s %s %d bytes sha256=%s\n", a.ID, a.File, a.Size, a.SHA256)
	}
	return nil
}

func knownArtifacts() string {
	var ids []string
	for id := range updatelib.ArtifactTypes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return strings.Join(ids, ", ")
}

// zipDir packs a recipes folder. Names are sorted and times left out, so the
// same folder always gives the same file and ovens that have it skip it.
func zipDir(dir, dest string) error {
	f, err := os.CreateTemp(filepath.Dir(dest), ".recipes-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	zw := zip.NewWriter(f)
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", path)
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: filepath.ToSlash(name), Method: zip.Deflate})
		if err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		_, err = io.Copy(w, in)
		return err
	})
	if err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		return err
	}
	return os.Rename(f.Name(), dest)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyAtomic(source, dest string, mode os.FileMode) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeReaderAtomic(dest, in, mode)
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	return writeReaderAtomic(path, strings.NewReader(string(b)), mode)
}

func writeReaderAtomic(path string, r io.Reader, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, r); err != nil {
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
	return os.Rename(name, path)
}

func writeExclusive(path string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// bundle zips a published repository directory (manifest.json, manifest.sig and the
// artifacts the manifest names) into one file for /local's "Install from a file". It signs
// nothing: the oven checks the same signature it checks for a download.
func bundle(args []string) error {
	fs := flag.NewFlagSet("bundle", flag.ContinueOnError)
	repo := fs.String("repo", "", "published repository directory (publish -out)")
	out := fs.String("out", "", "bundle .zip to write")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *repo == "" || *out == "" {
		return errors.New("-repo and -out are required")
	}
	manifestBytes, err := os.ReadFile(filepath.Join(*repo, "manifest.json"))
	if err != nil {
		return err
	}
	var m updatelib.Manifest
	if err := json.Unmarshal(manifestBytes, &m); err != nil {
		return fmt.Errorf("manifest.json: %w", err)
	}
	names := []string{"manifest.json", "manifest.sig"}
	for _, a := range m.Artifacts {
		if !updatelib.SafeRelativePath(a.File) {
			return fmt.Errorf("unsafe artifact path %q", a.File)
		}
		names = append(names, a.File)
	}
	f, err := os.CreateTemp(filepath.Dir(*out), ".bundle-*.zip")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	zw := zip.NewWriter(f)
	for _, name := range names {
		src, err := os.Open(filepath.Join(*repo, filepath.FromSlash(name)))
		if err != nil {
			f.Close()
			return err
		}
		// APKs are already compressed; store them so the oven reads them straight through.
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: time.Now()})
		if err == nil {
			_, err = io.Copy(w, src)
		}
		src.Close()
		if err != nil {
			f.Close()
			return err
		}
	}
	if err := zw.Close(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, *out); err != nil {
		return err
	}
	fmt.Printf("bundled %s sequence=%d into %s\n", m.Release, m.Sequence, *out)
	return nil
}
