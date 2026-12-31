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
	m, err := partition(context.Background(), d, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("boot %s, data %s, AutoPlay service %s before", m.Boot, m.Data, before)
	if after := serviceStatus(t); after != before {
		t.Errorf("AutoPlay service is %s, was %s", after, before)
	}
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
