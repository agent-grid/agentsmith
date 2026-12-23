package stats

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/shirou/gopsutil/v4/disk"
)

func TestDataMounts(t *testing.T) {
	p := func(dev, mount, fs string, opts ...string) disk.PartitionStat {
		return disk.PartitionStat{Device: dev, Mountpoint: mount, Fstype: fs, Opts: append([]string{"rw"}, opts...)}
	}
	ro := func(dev, mount, fs string) disk.PartitionStat {
		return disk.PartitionStat{Device: dev, Mountpoint: mount, Fstype: fs, Opts: []string{"ro"}}
	}
	for _, c := range []struct {
		name, goos string
		in         []disk.PartitionStat
		want       []string
	}{
		{"linux", "linux", []disk.PartitionStat{
			p("/dev/sdb1", "/mnt/data", "ext4"), p("/dev/sda1", "/", "ext4"),
			p("/dev/sda1", "/var/lib/docker", "ext4"), // the same device again
			p("/dev/sdc", "/srv", "xfs"),
			p("/dev/sda2", "/boot", "ext4"), p("/dev/sda15", "/boot/efi", "vfat"),
			p("tmpfs", "/run", "tmpfs"), p("overlay", "/var/lib/docker/overlay2/x/merged", "overlay"),
			ro("/dev/loop0", "/snap/core/1", "squashfs"), p("/dev/loop1", "/mnt/image", "ext4"),
			p("/dev/sdd", "/snap/data", "ext4"), p("/dev/sde", "/bootstrap", "ext4"),
			p("files.example.com:/x", "/mnt/nfs", "nfs4"), ro("/dev/sdf", "/mnt/iso", "ext4"),
		}, []string{"/", "/bootstrap", "/mnt/data", "/srv"}},
		// A CI host: the root, a separate /boot and a data disk, all ext4.
		{"root, boot and data disk", "linux", []disk.PartitionStat{
			p("/dev/sda1", "/", "ext4"), p("/dev/sda16", "/boot", "ext4"), p("/dev/sdb1", "/mnt", "ext4"),
		}, []string{"/", "/mnt"}},
		{"container", "linux", []disk.PartitionStat{p("/dev/sda1", "/etc/hosts", "ext4"), p("/dev/sda1", "/data", "ext4")}, []string{"/data"}},
		{"macOS", "darwin", []disk.PartitionStat{
			ro("/dev/disk3s5s1", "/", "apfs"), p("/dev/disk3s1", "/System/Volumes/Data", "apfs"),
			p("/dev/disk3s3", "/Volumes/Recovery", "apfs"), p("/dev/disk3s7", "/nix", "apfs"),
			p("/dev/disk1s1", "/System/Volumes/iSCPreboot", "apfs"),
			ro("/dev/disk5s1", "/Library/Developer/CoreSimulator/Volumes/x", "apfs"),
			ro("/dev/disk8s1", "/Volumes/Installer", "hfs"),
			p("/dev/disk10s1", "/Volumes/Builds", "apfs"), p("/dev/disk12s2", "/Volumes/Old", "hfs"),
		}, []string{"/", "/Volumes/Builds", "/Volumes/Old"}},
		{"windows", "windows", []disk.PartitionStat{p("D:", "D:", "NTFS"), p("C:", "C:", "NTFS", "compress"), p("E:", "E:", "ReFS"), ro("F:", "F:", "CDFS"), p("G:", "G:", "FAT32")},
			[]string{"C:", "D:", "E:"}},
	} {
		var got []string
		for _, m := range dataMounts(c.goos, c.in) {
			got = append(got, m.Mountpoint)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// A hung mount leaves the list out; it is not read again until it answers,
// and the late answer is dropped.
func TestDisksHungMount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Sampler{}
		release := make(chan struct{})
		var calls atomic.Int32
		read := func(context.Context) []api.DiskMount {
			if calls.Add(1) == 1 {
				<-release
				return []api.DiskMount{{Mount: "/stale"}}
			}
			return []api.DiskMount{{Mount: "/"}}
		}
		start := time.Now()
		if got := s.disks(t.Context(), read); got != nil || time.Since(start) != disksTimeout {
			t.Fatalf("hung read: %v after %v", got, time.Since(start))
		}
		if got := s.disks(t.Context(), read); got != nil || calls.Load() != 1 {
			t.Fatalf("while hung: %v, %d reads", got, calls.Load())
		}
		close(release)
		synctest.Wait()
		if got := s.disks(t.Context(), read); len(got) != 1 || got[0].Mount != "/" || calls.Load() != 2 {
			t.Fatalf("after: %v, %d reads", got, calls.Load())
		}
	})
}

// This machine's own list is within the contract.
func TestReadDisks(t *testing.T) {
	got := readDisks(t.Context())
	if len(got) > api.MaxDisks {
		t.Fatalf("%d disks", len(got))
	}
	for _, d := range got {
		if d.Mount == "" || d.Total < minDiskBytes || d.Used > d.Total {
			t.Fatal("a disk outside the contract")
		}
	}
}
