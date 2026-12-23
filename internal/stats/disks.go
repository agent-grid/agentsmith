package stats

import (
	"cmp"
	"context"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/shirou/gopsutil/v4/disk"
)

const (
	// disksTimeout: a hung network mount can block the mount list itself, and
	// must not hold up the sample.
	disksTimeout = 2 * time.Second
	// minDiskBytes leaves out service partitions and the installer images
	// build jobs mount for a moment, which are full by design.
	minDiskBytes = 4 << 30
)

// dataFS are the local filesystems that hold data. Everything else is left
// out: memory and layered ones, network shares, vfat (EFI) and disc images.
var dataFS = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true,
	"apfs": true, "hfs": true, "ntfs": true, "ntfs3": true, "refs": true,
}

// apfsDisk is the container part of an APFS volume's device: volumes of one
// container (/dev/disk3s1, /dev/disk3s5s1) share its space.
var apfsDisk = regexp.MustCompile(`^(/dev/disk\d+)s\d+`)

// dataMounts picks the data filesystems out of the mounted ones, one per
// device, by mount (SPEC.md §3.3).
func dataMounts(goos string, parts []disk.PartitionStat) []disk.PartitionStat {
	byDevice := map[string]disk.PartitionStat{}
	for _, p := range parts {
		fs := strings.ToLower(p.Fstype)
		if !dataFS[fs] || systemMount(goos, p.Mountpoint) || strings.HasPrefix(p.Device, "/dev/loop") {
			continue
		}
		// A read-only filesystem can't fill up. macOS mounts its root
		// read-only, but the root's container is the machine's own disk.
		if slices.Contains(p.Opts, "ro") && !(goos == "darwin" && p.Mountpoint == "/") {
			continue
		}
		device := p.Device
		if m := apfsDisk.FindStringSubmatch(device); fs == "apfs" && m != nil {
			device = m[1]
		}
		// Of a device mounted twice, the shortest mount.
		if old, ok := byDevice[device]; !ok || cmp.Or(cmp.Compare(len(p.Mountpoint), len(old.Mountpoint)), cmp.Compare(p.Mountpoint, old.Mountpoint)) < 0 {
			byDevice[device] = p
		}
	}
	out := make([]disk.PartitionStat, 0, len(byDevice))
	for _, p := range byDevice {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b disk.PartitionStat) int { return cmp.Compare(a.Mountpoint, b.Mountpoint) })
	return out
}

func systemMount(goos, mount string) bool {
	under := func(dirs ...string) bool {
		return slices.ContainsFunc(dirs, func(d string) bool { return mount == d || strings.HasPrefix(mount, d+"/") })
	}
	switch goos {
	case "windows":
		return false
	case "darwin":
		return under("/System", "/private/var", "/Library/Developer", "/Volumes/Recovery")
	}
	// /etc: a container's bind-mounted hosts and resolv.conf.
	return under("/boot", "/efi", "/snap", "/var/lib/snapd", "/etc")
}

// readDisks reads every data filesystem's use. A list with some drives
// unreadable is still a list; nil when there is none.
func readDisks(ctx context.Context) []api.DiskMount {
	parts, _ := disk.PartitionsWithContext(ctx, false)
	var out []api.DiskMount
	for _, p := range dataMounts(runtime.GOOS, parts) {
		if len(p.Mountpoint) > api.MaxMountLen || !localDisk(p.Mountpoint) {
			continue
		}
		u, err := disk.UsageWithContext(ctx, p.Mountpoint)
		if err != nil || u.Total < minDiskBytes {
			continue
		}
		if out = append(out, api.DiskMount{Mount: p.Mountpoint, Total: u.Total, Used: u.Used}); len(out) == api.MaxDisks {
			break
		}
	}
	return out
}

// disks runs read, for at most disksTimeout. A read that hangs leaves the
// list out of the samples until it returns; it is never started twice, and
// its late answer is dropped as stale.
func (s *Sampler) disks(ctx context.Context, read func(context.Context) []api.DiskMount) []api.DiskMount {
	if s.pending != nil {
		select {
		case <-s.pending:
			s.pending = nil
		default:
			return nil
		}
	}
	done := make(chan []api.DiskMount, 1)
	go func() { done <- read(ctx) }()
	timer := time.NewTimer(disksTimeout)
	defer timer.Stop()
	select {
	case out := <-done:
		return out
	case <-timer.C:
	case <-ctx.Done():
	}
	s.pending = done
	return nil
}
