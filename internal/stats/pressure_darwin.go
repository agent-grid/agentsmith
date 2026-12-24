package stats

import (
	"sync"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// From mach/host_info.h: the flavor of host_statistics64 that has the swap
// counters, and where they are in vm_statistics64, in 8-byte words.
const (
	hostVMInfo64  = 4
	vmStatWords   = 32 // more than the struct has: the kernel fills what it knows
	vmStatSwapIn  = 14
	vmStatSwapOut = 15
)

// thermalName is kOSThermalNotificationPressureLevelName of
// libkern/OSThermalNotification.h.
const thermalName = "com.apple.system.thermalpressurelevel"

// darwinCalls are the libSystem functions, loaded once and without cgo, as
// gopsutil does for the CPU.
type darwinCalls struct {
	host         uint32
	hostStats64  func(host uint32, flavor int32, info unsafe.Pointer, count *uint32) int32
	notifyState  func(token int32, state *uint64) uint32
	thermalToken int32
	thermalOK    bool
}

var loadDarwin = sync.OnceValue(func() *darwinCalls {
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return nil
	}
	// load binds a function, unless this macOS does not have it.
	load := func(fn any, name string) bool {
		sym, err := purego.Dlsym(lib, name)
		if err != nil {
			return false
		}
		purego.RegisterFunc(fn, sym)
		return true
	}
	c := &darwinCalls{}
	var hostSelf func() uint32
	if load(&hostSelf, "mach_host_self") && load(&c.hostStats64, "host_statistics64") {
		c.host = hostSelf() // once: every call adds a reference to the port
	}
	var register func(name string, token *int32) uint32
	if load(&register, "notify_register_check") && load(&c.notifyState, "notify_get_state") {
		c.thermalOK = register(thermalName, &c.thermalToken) == 0
	}
	return c
})

// readPressure reads macOS' memory and thermal pressure levels and its swap
// counters.
func readPressure() pressureReading {
	var r pressureReading
	if v, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level"); err == nil && knownMemLevel(int(v)) {
		r.memLevel = new(int(v))
	}
	c := loadDarwin()
	if c == nil {
		return r
	}
	if page, err := unix.SysctlUint32("vm.pagesize"); err == nil && c.host != 0 {
		var stat [vmStatWords]uint64
		count := uint32(vmStatWords * 2) // in 4-byte words
		if c.hostStats64(c.host, hostVMInfo64, unsafe.Pointer(&stat), &count) == 0 && count >= 2*(vmStatSwapOut+1) {
			r.swapIn, r.swapOut = new(stat[vmStatSwapIn]*uint64(page)), new(stat[vmStatSwapOut]*uint64(page))
		}
	}
	if c.thermalOK {
		var state uint64
		if c.notifyState(c.thermalToken, &state) == 0 && state <= api.MaxThermal {
			r.thermal = new(int(state))
		}
	}
	return r
}

func knownMemLevel(v int) bool {
	return v == api.MemLevelNormal || v == api.MemLevelWarn || v == api.MemLevelCritical
}
