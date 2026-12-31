package stick

import (
	"context"
	"os"
	"strings"
	"testing"
)

func serviceStatus(t *testing.T) string {
	t.Helper()
	out, err := powershell(context.Background(), "[string](Get-Service ShellHWDetection).Status")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func checkLayout(t *testing.T, id string) {
	t.Helper()
	out, err := powershell(context.Background(), `(Get-Partition -DiskNumber `+id+` | Sort-Object PartitionNumber | ForEach-Object {
  $v = $_ | Get-Volume
  "$($_.PartitionNumber) $($_.Offset) $($_.MbrType) $($_.IsActive) $($v.FileSystem) $($v.FileSystemLabel)"
}) -join '|'`)
	if err != nil {
		t.Fatal(err)
	}
	want := "1 1048576 12 True FAT32 JUNEBOOT|2 4296015872 7 False exFAT JUNE"
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("layout is %q, want %q", got, want)
	}
}

// TestPartitionDisk erases disk number JUNE_TEST_DISK, which must be an
// attached VHD (with JUNE_USB_ALLOW_VHD=1).  It needs an elevated shell.
func TestPartitionDisk(t *testing.T) {
	id := os.Getenv("JUNE_TEST_DISK")
	if id == "" || !allowVirtual() {
		t.Skip("JUNE_TEST_DISK and JUNE_USB_ALLOW_VHD are not set")
	}
	out, err := powershell(context.Background(), "[string](Get-Disk -Number "+id+").BusType")
	if err != nil {
		t.Fatal(err)
	}
	if bus := strings.TrimSpace(string(out)); bus != "File Backed Virtual" {
		t.Fatalf("disk %s is %q, not a VHD", id, bus)
	}
	before := serviceStatus(t)
	d, err := lookupDrive(id)
	if err != nil {
		t.Fatal(err)
	}
	m, err := partition(context.Background(), d, func(format string, a ...any) {
		t.Logf(format, a...)
		if strings.Contains(format, "trying diskpart") {
			t.Error("the Storage cmdlets failed")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	checkLayout(t, id)
	t.Logf("boot %s, data %s, AutoPlay service %s before", m.Boot, m.Data, before)
	if after := serviceStatus(t); after != before {
		t.Errorf("AutoPlay service is %s, was %s", after, before)
	}
	// The fallback must leave the same layout.
	n, err := diskNumber(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := diskpartPartition(context.Background(), n, t.Logf); err != nil {
		t.Fatal(err)
	}
	if _, err := juneLetters(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	checkLayout(t, id)
	// The first run started from an empty disk; this one has partitions to erase.
	if err := storagePartition(context.Background(), n, t.Logf); err != nil {
		t.Fatal(err)
	}
	checkLayout(t, id)
	resume := pauseAutoPlay(context.Background(), t.Logf)
	if before == "Running" {
		if s := serviceStatus(t); s != "Stopped" {
			t.Errorf("AutoPlay service is %s while paused", s)
		}
	}
	resume()
	if after := serviceStatus(t); after != before {
		t.Errorf("AutoPlay service is %s after resuming, was %s", after, before)
	}
}
