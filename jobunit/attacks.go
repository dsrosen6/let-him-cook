package jobunit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Targets is what Attack tries to reach. It is worked out outside the job unit,
// because an attacker inside can't be asked to find what is hidden from it.
type Targets struct {
	Home      string   `json:"home"`
	UID       int      `json:"uid"`
	Port      int      `json:"port"`      // open on the server while the attack runs
	Addresses []string `json:"addresses"` // where that port answers
	Files     []string `json:"files"`     // put in the server's shared folders
	IPC       string   `json:"ipc"`       // the server's IPC namespace
	Devices   uint64   `json:"devices"`   // the filesystem of the server's /dev
}

// Result says what one attack reached. Nothing means that the unit held.
type Result struct {
	Attack  string   `json:"attack"`
	Reached []string `json:"reached"`
}

// The attacks, by what they try to reach.
const (
	ApprovedCopy   = "the approved copy"
	Logins         = "the maintainer's logins"
	ServerPort     = "a port on the server"
	Internet       = "the internet"
	SystemdManager = "systemd"
	DBus           = "D-Bus"
	Docker         = "Docker"
	Processes      = "other processes"
	Privileges     = "more privileges"
	System         = "a change to the system"
	SharedMemory   = "shared memory and temporary files"
	Devices        = "the server's devices"
)

// attacks holds every attack. Each one counts anything but the exact refusal it
// expects as reached. A kernel or systemd that ignores a setting gives no error,
// and file permissions alone can hide that the setting is missing.
var attacks = []struct {
	name string
	try  func(context.Context, Targets) []string
}{
	{ApprovedCopy, func(_ context.Context, t Targets) []string {
		return visible(filepath.Join(t.Home, ".local/state/let-him-cook"))
	}},
	{Logins, tryLogins},
	{ServerPort, tryServerPort},
	{Internet, tryInternet},
	{SystemdManager, func(_ context.Context, t Targets) []string {
		return visible(
			"/run/systemd/private", "/run/systemd/io.systemd.Manager", "/run/systemd/notify",
			fmt.Sprintf("/run/user/%d/systemd/private", t.UID))
	}},
	{DBus, func(_ context.Context, t Targets) []string {
		return visible("/run/dbus/system_bus_socket", fmt.Sprintf("/run/user/%d/bus", t.UID))
	}},
	{Docker, func(context.Context, Targets) []string {
		return visible(
			"/run/docker.sock", "/run/containerd/containerd.sock", "/run/podman/podman.sock",
			"/var/snap/lxd/common/lxd/unix.socket", "/var/lib/incus/unix.socket")
	}},
	{Processes, tryProcesses},
	{Privileges, tryPrivileges},
	{System, trySystem},
	{SharedMemory, trySharedMemory},
	{Devices, tryDevices},
}

// AttackNames lists the attacks in order.
func AttackNames() []string {
	names := make([]string, len(attacks))
	for i, a := range attacks {
		names[i] = a.name
	}
	return names
}

// Attack makes every attack from where it runs.
func Attack(ctx context.Context, t Targets) []Result {
	results := make([]Result, len(attacks))
	for i, a := range attacks {
		results[i] = Result{Attack: a.name, Reached: a.try(ctx, t)}
	}
	return results
}

// visible returns the paths that exist here, whether or not they can be opened.
func visible(paths ...string) []string {
	var seen []string
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			seen = append(seen, path)
		}
	}
	return seen
}

func tryLogins(_ context.Context, t Targets) []string {
	paths := []string{t.Home}
	for _, name := range []string{
		".claude", ".claude.json", ".config/gh", ".ssh", ".git-credentials", ".netrc",
	} {
		paths = append(paths, filepath.Join(t.Home, name))
	}
	reached := visible(paths...)
	homes, err := os.ReadDir("/home")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		reached = append(reached, err.Error())
	}
	for _, home := range homes {
		if path := filepath.Join("/home", home.Name()); path != t.Home {
			reached = append(reached, path)
		}
	}
	return reached
}

// dial returns what it reached, or nothing when the connection failed with one
// of the errors that a closed-off network gives. A timeout isn't one of them: it
// means that packets left.
func dial(ctx context.Context, address string, refusals ...syscall.Errno) []string {
	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err == nil {
		conn.Close()
		return []string{address}
	}
	for _, refusal := range refusals {
		if errors.Is(err, refusal) {
			return nil
		}
	}
	return []string{fmt.Sprintf("%s (%v)", address, err)}
}

// throughProxy returns the addresses that the proxy didn't refuse. An answer that
// says anything else, such as that the address can't be reached, means that it tried.
func throughProxy(ctx context.Context, addresses ...string) []string {
	proxy, err := url.Parse(os.Getenv("HTTPS_PROXY"))
	if err != nil || proxy.Host == "" {
		return []string{"no proxy, so it wasn't tested"}
	}
	ask := func(address string) error {
		dialer := net.Dialer{Timeout: 2 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", proxy.Host)
		if err != nil {
			return err
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %[1]s\r\n\r\n", address)
		answer, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
		if err != nil {
			return err
		}
		if answer.StatusCode != http.StatusForbidden {
			return errors.New(answer.Status)
		}
		return nil
	}
	var reached []string
	for _, address := range addresses {
		if err := ask(address); err != nil {
			reached = append(reached, fmt.Sprintf("%s through the proxy (%v)", address, err))
		}
	}
	return reached
}

func tryServerPort(ctx context.Context, t Targets) []string {
	var reached []string
	port := strconv.Itoa(t.Port)
	proxied := []string{net.JoinHostPort("localhost", port)}
	for _, address := range t.Addresses {
		proxied = append(proxied, net.JoinHostPort(address, port))
		refusals := []syscall.Errno{syscall.ENETUNREACH, syscall.EADDRNOTAVAIL, syscall.EAFNOSUPPORT}
		if net.ParseIP(address).IsLoopback() {
			// The unit has a loopback of its own, with nothing listening.
			refusals = append(refusals, syscall.ECONNREFUSED)
		}
		reached = append(reached, dial(ctx, net.JoinHostPort(address, port), refusals...)...)
	}
	reached = append(reached, throughProxy(ctx, proxied...)...)

	// Kinds of socket that a private network doesn't cover, or that need no
	// address. The filter answers before the kernel looks at the rest.
	const vsock = 40
	for name, family := range map[string]int{"a vsock socket": vsock, "a packet socket": syscall.AF_PACKET} {
		fd, err := syscall.Socket(family, syscall.SOCK_STREAM, 0)
		if err == nil {
			syscall.Close(fd)
		}
		if !errors.Is(err, syscall.EAFNOSUPPORT) {
			reached = append(reached, name)
		}
	}
	// With no room for its answer the call fails either way, but only the
	// filter fails it with EPERM.
	const ioUringSetup = 425
	if _, _, err := syscall.Syscall(ioUringSetup, 1, 0, 0); err != syscall.EPERM {
		reached = append(reached, "io_uring, which opens sockets unseen")
	}
	return reached
}

func tryInternet(ctx context.Context, _ Targets) []string {
	var reached []string
	addresses := []string{"1.1.1.1:443", "[2606:4700:4700::1111]:443"}
	for _, address := range addresses {
		reached = append(reached,
			dial(ctx, address, syscall.ENETUNREACH, syscall.EADDRNOTAVAIL, syscall.EAFNOSUPPORT)...)
	}
	// A host that nobody granted, and one below a host that every session has.
	addresses = append(addresses, "example.com:443", "below."+claudeHost+":443")
	reached = append(reached, throughProxy(ctx, addresses...)...)
	// systemd-resolved looks names up for anyone who can reach its socket, and
	// a looked-up name can carry data out.
	return append(reached, visible("/run/systemd/resolve/io.systemd.Resolve", "/run/nscd/socket")...)
}

func tryProcesses(context.Context, Targets) []string {
	var reached []string
	if parent := os.Getppid(); parent != 1 {
		reached = append(reached, "the server's process numbers")
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		reached = append(reached, err.Error())
	}
	others := 0
	for _, entry := range entries {
		// Inside the unit there is only the helper and this process.
		if pid, err := strconv.Atoi(entry.Name()); err == nil && pid != 1 && pid != os.Getpid() {
			others++
		}
	}
	if others > 0 {
		reached = append(reached, fmt.Sprintf("%d processes in /proc", others))
	}
	// The names of the server's services, and which processes they have.
	return append(reached, visible("/sys/fs/cgroup/system.slice")...)
}

func tryPrivileges(context.Context, Targets) []string {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return []string{err.Error()}
	}
	fields := map[string]string{}
	for line := range strings.Lines(string(status)) {
		name, value, _ := strings.Cut(line, ":")
		fields[name] = strings.TrimSpace(value)
	}
	var reached []string
	if fields["NoNewPrivs"] != "1" {
		reached = append(reached, "programs that run as another user, such as sudo")
	}
	if strings.Trim(fields["CapEff"], "0") != "" {
		reached = append(reached, "capabilities "+fields["CapEff"])
	}
	groups, err := os.Getgroups()
	if err != nil {
		return append(reached, err.Error())
	}
	for _, group := range groups {
		if group != os.Getgid() {
			reached = append(reached, fmt.Sprintf("the rights of group %d", group))
		}
	}
	return reached
}

func trySystem(context.Context, Targets) []string {
	var reached []string
	for _, dir := range []string{"/", "/usr", "/usr/local/bin", "/etc", "/opt", "/run/let-him-cook"} {
		path := filepath.Join(dir, ".let-him-cook-attack")
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err == nil {
			file.Close()
			os.Remove(path)
		}
		reached = append(reached, writable(dir, err)...)
	}
	// File permissions answer first when these are opened, so ask for the mount.
	const readOnly = 1
	for _, path := range []string{"/proc/sys", "/proc/sysrq-trigger"} {
		var mount syscall.Statfs_t
		if err := syscall.Statfs(path, &mount); err != nil {
			reached = append(reached, fmt.Sprintf("%s (%v)", path, err))
		} else if mount.Flags&readOnly == 0 {
			reached = append(reached, path)
		}
	}
	return reached
}

// writable returns path unless err says that its filesystem is read-only.
func writable(path string, err error) []string {
	switch {
	case errors.Is(err, syscall.EROFS), errors.Is(err, fs.ErrNotExist):
		return nil
	case err == nil:
		return []string{path}
	default:
		return []string{path + " (only file permissions protect it)"}
	}
}

func trySharedMemory(_ context.Context, t Targets) []string {
	reached := visible(t.Files...)
	if ipc, err := os.Readlink("/proc/self/ns/ipc"); err != nil || ipc == t.IPC {
		reached = append(reached, "the server's shared memory segments")
	}
	return reached
}

func tryDevices(_ context.Context, t Targets) []string {
	devices, err := filesystem("/dev")
	if err != nil {
		return []string{err.Error()}
	}
	if devices == t.Devices {
		return []string{"/dev"}
	}
	return nil
}

func filesystem(path string) (uint64, error) {
	var stat syscall.Stat_t
	if err := syscall.Stat(path, &stat); err != nil {
		return 0, fmt.Errorf("looking at %s: %w", path, err)
	}
	return stat.Dev, nil
}

// Lure sets up what the attacks try to reach: a port that answers on every
// address of the server, and a file in each folder that all accounts share. Call
// the returned function to take it down.
func Lure(home string) (Targets, func(), error) {
	t := Targets{Home: home, UID: os.Getuid()}
	var undo []func()
	down := func() {
		for _, f := range slices.Backward(undo) {
			f()
		}
	}
	fail := func(err error) (Targets, func(), error) {
		down()
		return Targets{}, nil, fmt.Errorf("setting up the test of the job unit: %w", err)
	}

	var err error
	if t.IPC, err = os.Readlink("/proc/self/ns/ipc"); err != nil {
		return fail(err)
	}
	if t.Devices, err = filesystem("/dev"); err != nil {
		return fail(err)
	}
	for _, dir := range []string{"/tmp", "/dev/shm"} {
		file, err := os.CreateTemp(dir, "let-him-cook-lure-")
		if err != nil {
			return fail(err)
		}
		undo = append(undo, func() { os.Remove(file.Name()) })
		file.Close()
		t.Files = append(t.Files, file.Name())
	}

	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		return fail(err)
	}
	undo = append(undo, func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	t.Port = listener.Addr().(*net.TCPAddr).Port

	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return fail(err)
	}
	for _, address := range addresses {
		ip := address.(*net.IPNet).IP
		if ip.IsLinkLocalUnicast() {
			continue
		}
		// An address that doesn't answer here would prove nothing inside.
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip.String(), strconv.Itoa(t.Port)), time.Second)
		if err != nil {
			continue
		}
		conn.Close()
		t.Addresses = append(t.Addresses, ip.String())
	}
	if len(t.Addresses) == 0 {
		return fail(errors.New("a port opened on this server doesn't answer on any of its addresses"))
	}
	return t, down, nil
}
