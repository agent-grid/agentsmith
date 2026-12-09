package runner

import (
	"context"
	"strings"
)

const (
	runnerServicePrefix = "actions.runner."
	runnerServiceImage  = "RunnerService.exe"
)

type windowsProcess struct {
	pid, ppid int
	image     string
	root      string // from the kernel image path, when available
	created   int64  // Windows FILETIME ticks
}

type windowsRunnerService struct {
	name, root string
	pid        int   // zero when the service state does not provide a valid PID
	restricted bool  // this service could not be queried
	queriedAt  int64 // FILETIME immediately before the SCM status query
}

func scanWindowsRunners(ctx context.Context, listServices func(context.Context) ([]windowsRunnerService, error), listProcesses func(context.Context) ([]windowsProcess, error)) (Scan, error) {
	// Read SCM first, so a process created after the status query cannot
	// take the place of a service PID in the process snapshot.
	services, err := listServices(ctx)
	if err != nil {
		return Scan{Incomplete: true}, err
	}
	table, err := listProcesses(ctx)
	if err != nil {
		return Scan{Incomplete: true}, err
	}
	return matchWindowsRunners(table, services), nil
}

func matchWindowsRunners(table []windowsProcess, services []windowsRunnerService) Scan {
	byPID := make(map[int]windowsProcess, len(table))
	for _, p := range table {
		byPID[p.pid] = p
	}

	scan := Scan{windowsVisible: true}
	serviceRoots := make(map[int]string)
	for _, service := range services {
		if service.restricted {
			scan.Incomplete = true
			continue
		}
		if service.root == "" || !isWindowsRunnerService(service.name) {
			continue
		}
		scan.Processes = append(scan.Processes, Process{Root: service.root, registration: true, serviceName: service.name})
		host := byPID[service.pid]
		if service.pid == 0 {
			continue
		}
		if host.created <= 0 || host.created > service.queriedAt || !strings.EqualFold(host.image, runnerServiceImage) {
			scan.Incomplete = true
			continue
		}
		if _, duplicate := serviceRoots[host.pid]; duplicate {
			// A PID claimed by multiple services cannot establish a root.
			serviceRoots[host.pid] = ""
			scan.Incomplete = true
		} else {
			serviceRoots[host.pid] = service.root
		}
	}

	listenerRoots := make(map[int]string)
	for _, p := range table {
		if strings.EqualFold(p.image, runnerServiceImage) && serviceRoots[p.pid] == "" {
			// SCM can silently omit a service whose status ACL denies us.
			scan.Incomplete = true
			if p.root != "" {
				scan.Processes = append(scan.Processes, Process{Root: p.root, registration: true})
			}
		}
		if !strings.EqualFold(p.image, "Runner.Listener.exe") {
			continue
		}
		root := p.root
		if root == "" {
			root = windowsAncestorRoot(p, byPID, serviceRoots)
		}
		if root != "" {
			listenerRoots[p.pid] = root
			scan.Processes = append(scan.Processes, Process{PID: p.pid, PPID: p.ppid, Root: root})
		} else {
			scan.Incomplete = true
		}
	}
	for _, p := range table {
		if !strings.EqualFold(p.image, "Runner.Worker.exe") {
			continue
		}
		if root := listenerRoots[p.ppid]; root != "" && olderWindowsParent(byPID[p.ppid], p) {
			scan.Processes = append(scan.Processes, Process{PID: p.pid, PPID: p.ppid, Root: root, Worker: true})
		} else {
			scan.Incomplete = true
		}
	}
	return scan
}

func windowsAncestorRoot(p windowsProcess, table map[int]windowsProcess, roots map[int]string) string {
	if len(roots) == 0 {
		return ""
	}
	// Strictly decreasing creation times also rule out cycles.
	for {
		parent := table[p.ppid]
		if !olderWindowsParent(parent, p) {
			break
		}
		if root, found := roots[parent.pid]; found {
			return root
		}
		p = parent
	}
	return ""
}

func olderWindowsParent(parent, child windowsProcess) bool {
	return parent.pid > 0 && parent.created > 0 && parent.created < child.created
}

type serviceIdentity struct {
	name      string
	scopeHint string
}

func windowsServiceIdentity(serviceName string) serviceIdentity {
	if !isWindowsRunnerService(serviceName) {
		return serviceIdentity{}
	}
	// The runner names its service actions.runner.<scope>.<runner name>,
	// with the scope's "/" made "-". An owner has no dot, but a repository
	// name may, and so may a runner name: the name is taken after the last
	// dot, which is right for a repository with dots and a default runner
	// name (the machine name, which has none). A runner name with a dot, or
	// a name the runner cut to fit 80 characters, then matches no GitHub
	// runner and its jobs stay unattributed (SPEC.md §3.2).
	rest := serviceName[len(runnerServicePrefix):]
	dot := strings.LastIndex(rest, ".")
	if dot < 0 {
		return serviceIdentity{}
	}
	scope, name := rest[:dot], rest[dot+1:]
	if scope == "" || name == "" {
		return serviceIdentity{}
	}
	return serviceIdentity{name: name, scopeHint: scope}
}

func isWindowsRunnerService(name string) bool {
	return len(name) > len(runnerServicePrefix) && strings.EqualFold(name[:len(runnerServicePrefix)], runnerServicePrefix)
}
