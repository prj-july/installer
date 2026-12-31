package update

import (
	"archive/zip"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	maxContentFiles = 100_000
	maxContentBytes = 2 << 30
)

// ValidateFile checks that a file is what its artifact type says, so a mix-up
// is caught by the publisher and again on the oven.
func ValidateFile(kind, path string) error {
	switch kind {
	case TypeAPK:
		return validateAPK(path)
	case TypeBinary:
		return validateBinary(path)
	case TypeContent:
		zr, err := zip.OpenReader(path)
		if err != nil {
			return fmt.Errorf("the recipes are not a ZIP: %w", err)
		}
		defer zr.Close()
		_, err = contentSize(&zr.Reader)
		return err
	}
	return fmt.Errorf("unsupported artifact type %q", kind)
}

func validateAPK(path string) error {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return fmt.Errorf("artifact is not a ZIP/APK: %w", err)
	}
	defer zr.Close()
	haveManifest, haveDex := false, false
	for _, f := range zr.File {
		switch f.Name {
		case "AndroidManifest.xml":
			haveManifest = true
		case "classes.dex":
			haveDex = true
		}
	}
	if !haveManifest || !haveDex {
		return errors.New("APK is missing AndroidManifest.xml or classes.dex")
	}
	return nil
}

// validateBinary accepts only what can run on the oven: a static 32-bit ARM
// executable.  A PC build would install fine and never start.
func validateBinary(path string) error {
	f, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("artifact is not a program: %w", err)
	}
	defer f.Close()
	if f.Class != elf.ELFCLASS32 || f.Machine != elf.EM_ARM || f.Type != elf.ET_EXEC {
		return fmt.Errorf("program is for %v %v, the oven needs static 32-bit ARM", f.Class, f.Machine)
	}
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return errors.New("program is not static; it cannot run on the oven")
		}
	}
	return nil
}

func contentSize(zr *zip.Reader) (int64, error) {
	var total uint64
	catalog := false
	if len(zr.File) > maxContentFiles {
		return 0, errors.New("the recipes ZIP has too many files")
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if !f.Mode().IsRegular() || !SafeRelativePath(f.Name) {
			return 0, fmt.Errorf("the recipes ZIP has an unsafe entry %q", f.Name)
		}
		catalog = catalog || f.Name == "catalog.json"
		if total += f.UncompressedSize64; total > maxContentBytes || f.UncompressedSize64 > maxContentBytes {
			return 0, errors.New("the recipes ZIP is too large")
		}
	}
	if !catalog {
		return 0, errors.New("the recipes ZIP has no catalog.json at the top")
	}
	return int64(total), nil
}

// ExtractContent unpacks a recipes ZIP into dir, which must not exist yet.
func ExtractContent(zipPath, dir string, haveSpace func(int64) error) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	size, err := contentSize(&zr.Reader)
	if err != nil {
		return err
	}
	if err := haveSpace(size); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if err := extractFile(f, filepath.Join(dir, filepath.FromSlash(f.Name))); err != nil {
			return fmt.Errorf("unpack %s: %w", f.Name, err)
		}
	}
	return nil
}

func extractFile(f *zip.File, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	in, err := f.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	// The ZIP's own size and CRC are checked at EOF; one extra byte finds a lying header.
	n, err := io.Copy(out, io.LimitReader(in, int64(f.UncompressedSize64)+1))
	if err == nil && n != int64(f.UncompressedSize64) {
		err = errors.New("size mismatch")
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}
