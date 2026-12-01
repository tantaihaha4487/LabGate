package machine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Runner interface {
	Command(context.Context, string, string, ...string) (string, error)
}
type ExecRunner struct{}

func (ExecRunner) Command(ctx context.Context, input, name string, args ...string) (string, error) {
	if !filepath.IsAbs(name) {
		return "", errors.New("command must be absolute")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	out, e := cmd.Output()
	if e != nil {
		return "", e
	}
	if len(out) > 1024*1024 {
		return "", errors.New("command output too large")
	}
	return strings.TrimSpace(string(out)), nil
}
func utilityPath(name string) string {
	for _, dir := range []string{"/usr/bin", "/usr/sbin", "/bin", "/sbin"} {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return path
		}
	}
	return "/usr/bin/" + name
}
func (m *Runtime) cmd(ctx context.Context, name string, args ...string) (string, error) {
	return m.Run.Command(ctx, "", utilityPath(name), args...)
}
func (m *Runtime) uid(ctx context.Context) (string, error) {
	v, e := m.cmd(ctx, "id", "-u", "guest")
	if e != nil {
		return "", e
	}
	n, e := strconv.Atoi(v)
	if e != nil || n <= 0 {
		return "", errors.New("invalid guest UID")
	}
	return v, nil
}
func (m *Runtime) locked(ctx context.Context) (bool, error) {
	v, e := m.cmd(ctx, "passwd", "-S", "guest")
	if e != nil {
		return false, e
	}
	f := strings.Fields(v)
	if len(f) < 2 || f[0] != "guest" {
		return false, errors.New("unknown account lock state")
	}
	switch f[1] {
	case "L", "LK":
		return true, nil
	case "P", "PS":
		return false, nil
	}
	return false, errors.New("unknown account lock state")
}
func (m *Runtime) sessions(ctx context.Context) (bool, error) {
	uid, e := m.uid(ctx)
	if e != nil {
		return false, e
	}
	v, e := m.cmd(ctx, "loginctl", "list-sessions", "--no-legend", "--no-pager")
	if e != nil {
		return false, e
	}
	for _, line := range strings.Split(v, "\n") {
		f := strings.Fields(line)
		if len(f) > 1 && f[1] == uid {
			return true, nil
		}
	}
	return false, nil
}
func exitCode(e error) int {
	var v interface{ ExitCode() int }
	if errors.As(e, &v) {
		return v.ExitCode()
	}
	return -1
}
func (m *Runtime) absent(ctx context.Context) error {
	uid, e := m.uid(ctx)
	if e != nil {
		return e
	}
	for _, flag := range []string{"-u", "-U"} {
		_, e = m.cmd(ctx, "pgrep", flag, uid)
		if exitCode(e) != 1 {
			return errors.New("guest processes exist or inventory failed")
		}
	}
	return nil
}
func (m *Runtime) kill(ctx context.Context) error {
	uid, e := m.uid(ctx)
	if e != nil {
		return e
	}
	m.cmd(ctx, "loginctl", "terminate-user", "guest")
	for _, sig := range []string{"-TERM", "-KILL"} {
		m.cmd(ctx, "pkill", sig, "-u", uid)
		m.cmd(ctx, "pkill", sig, "-U", uid)
		for i := 0; i < 20; i++ {
			if m.absent(ctx) == nil {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	return errors.New("guest processes remain")
}
func safeDir(p string, root bool) error {
	s, e := os.Lstat(p)
	if e != nil || !s.IsDir() || s.Mode()&os.ModeSymlink != 0 {
		return errors.New("unsafe directory")
	}
	var st unix.Stat_t
	if e = unix.Lstat(p, &st); e != nil {
		return e
	}
	if root && (st.Uid != 0 || s.Mode().Perm()&0022 != 0) {
		return errors.New("unsafe directory ownership")
	}
	return nil
}
func (m *Runtime) unmount(ctx context.Context, p string) error {
	_, e := m.cmd(ctx, "mountpoint", "--quiet", p)
	if e == nil {
		if _, e = m.cmd(ctx, "umount", p); e != nil {
			return e
		}
	} else if exitCode(e) != 32 && exitCode(e) != 1 {
		return errors.New("mount inventory failed")
	}
	_, e = m.cmd(ctx, "mountpoint", "--quiet", p)
	if e == nil {
		return errors.New("mount remains")
	}
	if exitCode(e) != 32 && exitCode(e) != 1 {
		return e
	}
	return nil
}
func (m *Runtime) seal(ctx context.Context) error {
	p := m.path("/home/guest")
	if e := m.absent(ctx); e != nil {
		return e
	}
	if e := safeDir(filepath.Dir(p), true); e != nil {
		return e
	}
	if e := m.unmountGuestHome(ctx, p); e != nil {
		return e
	}
	if e := os.MkdirAll(p, 0700); e != nil {
		return e
	}
	if e := safeDir(p, false); e != nil {
		return e
	}
	if e := os.Chown(p, 0, 0); e != nil {
		return e
	}
	return os.Chmod(p, 0700)
}

var mountPathEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

func guestMounts(ctx context.Context, r io.Reader, home string) ([]string, error) {
	var mounts []string
	hasMounts := false
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// mountinfo fields are separated by ASCII spaces. A pathname can
		// contain other whitespace that the kernel leaves unescaped.
		fields := strings.Split(scanner.Text(), " ")
		if len(fields) < 10 {
			return nil, errors.New("invalid mount inventory")
		}
		hasMounts = true
		target := mountPathEscapes.Replace(fields[4])
		if target != home && !strings.HasPrefix(target, home+"/") {
			continue
		}
		if filepath.Clean(target) != target {
			return nil, errors.New("invalid guest mount path")
		}
		mounts = append(mounts, target)
	}
	if !hasMounts {
		return nil, errors.Join(errors.New("missing mount inventory"), scanner.Err())
	}
	slices.SortFunc(mounts, func(a, b string) int {
		return strings.Count(b, "/") - strings.Count(a, "/")
	})
	return mounts, scanner.Err()
}

func (m *Runtime) unmountGuestHome(ctx context.Context, home string) error {
	inventory := func() ([]string, error) {
		f, err := os.Open(m.path("/proc/self/mountinfo"))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return guestMounts(ctx, f, home)
	}
	mounts, err := inventory()
	if err != nil || len(mounts) == 0 {
		return err
	}
	// Remove deeper paths first. Re-read the table after progress so a child
	// hidden by a stacked mount gets another chance once the stack changes.
	for len(mounts) > 0 {
		var lastErr error
		for _, target := range mounts {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := unmountGuestPath(target); err != nil {
				lastErr = err
			}
		}
		remaining, err := inventory()
		if err != nil {
			return err
		}
		if len(remaining) >= len(mounts) {
			return errors.Join(errors.New("guest mounts remain"), lastErr)
		}
		mounts = remaining
	}
	return nil
}

func openMountParent(target string) (int, error) {
	const flags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return -1, err
	}
	for part := range strings.SplitSeq(strings.Trim(filepath.Dir(target), "/"), "/") {
		if part == "" {
			continue
		}
		next, err := unix.Openat(fd, part, flags, 0)
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

func unmountGuestPath(target string) error {
	// Anchor each parent component without following symlinks. A final
	// symlink cannot redirect umount to a different mount either.
	fd, err := openMountParent(target)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	path := filepath.Join("/proc/self/fd", strconv.Itoa(fd), filepath.Base(target))
	err = unix.Unmount(path, unix.UMOUNT_NOFOLLOW)
	if errors.Is(err, unix.EBUSY) {
		// A stopped FUSE server can leave inaccessible descendants behind.
		// Guest processes are gone, so detach the guest-only mount tree and
		// let the caller verify that its paths are clear in this namespace.
		return unix.Unmount(path, unix.UMOUNT_NOFOLLOW|unix.MNT_DETACH)
	}
	return err
}

func scanGuestIPC(ctx context.Context, r io.Reader, idColumn, uid string, visit func(string) error) error {
	scanner := bufio.NewScanner(r)
	if !scanner.Scan() {
		return errors.Join(errors.New("missing IPC inventory header"), scanner.Err())
	}
	header := strings.Fields(scanner.Text())
	id := slices.Index(header, idColumn)
	owner, creator := slices.Index(header, "uid"), slices.Index(header, "cuid")
	if id < 0 || owner < 0 || creator < 0 {
		return errors.New("invalid IPC inventory header")
	}
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		fields := strings.Fields(scanner.Text())
		if len(fields) != len(header) {
			return errors.New("invalid IPC inventory record")
		}
		if fields[owner] == uid || fields[creator] == uid {
			n, err := strconv.ParseUint(fields[id], 10, 31)
			if err != nil {
				return errors.New("invalid IPC object ID")
			}
			if err := visit(strconv.FormatUint(n, 10)); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

func (m *Runtime) clearGuestIPC(ctx context.Context, uid, table, idColumn, option string) error {
	read := func(visit func(string) error) error {
		f, err := os.Open(m.path("/proc/sysvipc/" + table))
		if err != nil {
			return err
		}
		defer f.Close()
		return scanGuestIPC(ctx, f, idColumn, uid, visit)
	}
	// Scan the kernel inventory a line at a time. Batch deletion so large
	// inventories do not require a subprocess per object.
	const batchSize = 256
	var removalErr error
	args := make([]string, 0, batchSize*2)
	flush := func() {
		if len(args) > 0 {
			if _, err := m.cmd(ctx, "ipcrm", args...); err != nil && removalErr == nil {
				removalErr = err
			}
			args = args[:0]
		}
	}
	if err := read(func(id string) error {
		args = append(args, option, id)
		if len(args) == cap(args) {
			flush()
		}
		return nil
	}); err != nil {
		return err
	}
	flush()
	// A delete can race with normal removal. The fresh inventory determines
	// whether any matching object actually remains.
	err := read(func(string) error { return errors.New("guest IPC remains") })
	if err != nil {
		return errors.Join(err, removalErr)
	}
	return nil
}
func (m *Runtime) scratch(ctx context.Context) error {
	if e := m.absent(ctx); e != nil {
		return e
	}
	uid, e := m.uid(ctx)
	if e != nil {
		return e
	}
	paths := []string{"/tmp", "/var/tmp", "/dev/shm", "/dev/mqueue"}
	for _, p := range paths {
		p = m.path(p)
		if _, e := os.Lstat(p); os.IsNotExist(e) && strings.HasSuffix(p, "mqueue") {
			continue
		}
		if e := safeDir(p, false); e != nil {
			return e
		}
		if _, e = m.cmd(ctx, "find", p, "-xdev", "-depth", "-mindepth", "1", "-uid", uid, "-delete"); e != nil {
			return e
		}
		v, e := m.cmd(ctx, "find", p, "-xdev", "-mindepth", "1", "-uid", uid, "-print", "-quit")
		if e != nil || v != "" {
			return errors.New("guest scratch remains")
		}
	}
	return nil
}
func (m *Runtime) external(ctx context.Context) error {
	if e := m.absent(ctx); e != nil {
		return e
	}
	uid, e := m.uid(ctx)
	if e != nil {
		return e
	}
	var failures []error
	parent := m.path("/run/user")
	if e = os.MkdirAll(parent, 0755); e != nil {
		failures = append(failures, e)
	} else if e = safeDir(parent, true); e != nil {
		failures = append(failures, e)
	} else {
		p := filepath.Join(parent, uid)
		if e := m.unmount(ctx, p); e != nil {
			failures = append(failures, e)
		} else {
			_, e = m.cmd(ctx, "rm", "-rf", "--one-file-system", "--", p)
			if e != nil {
				failures = append(failures, e)
			}
		}
	}
	failures = append(failures,
		m.clearGuestIPC(ctx, uid, "msg", "msqid", "-q"),
		m.clearGuestIPC(ctx, uid, "shm", "shmid", "-m"),
		m.clearGuestIPC(ctx, uid, "sem", "semid", "-s"),
	)
	ring, e := m.cmd(ctx, "keyctl", "get_persistent", "@s", uid)
	if e != nil {
		failures = append(failures, e)
	} else if _, e = strconv.ParseUint(ring, 10, 64); e != nil {
		failures = append(failures, e)
	} else {
		if _, e = m.cmd(ctx, "keyctl", "clear", ring); e != nil {
			failures = append(failures, e)
		}
		v, e := m.cmd(ctx, "keyctl", "list", ring)
		if e != nil || v != "keyring is empty" {
			failures = append(failures, errors.New("guest keyring remains"))
		}
		if _, e = m.cmd(ctx, "keyctl", "unlink", ring, "@s"); e != nil {
			failures = append(failures, e)
		}
	}
	for _, p := range []string{"/var/mail", "/var/spool/mail"} {
		p = m.path(p)
		if _, e := os.Lstat(p); os.IsNotExist(e) {
			continue
		}
		canonical, e := filepath.EvalSymlinks(p)
		if e != nil || canonical != m.path("/var/mail") && canonical != m.path("/var/spool/mail") {
			failures = append(failures, errors.New("unsafe mailbox parent"))
			continue
		}
		var st unix.Stat_t
		if e = unix.Lstat(canonical, &st); e != nil || st.Uid != 0 || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0002 != 0 && st.Mode&unix.S_ISVTX == 0 {
			failures = append(failures, errors.New("unsafe mailbox permissions"))
			continue
		}
		mail := filepath.Join(canonical, "guest")
		if e = m.unmount(ctx, mail); e != nil {
			failures = append(failures, e)
		} else if _, e = m.cmd(ctx, "rm", "-rf", "--one-file-system", "--", mail); e != nil {
			failures = append(failures, e)
		}
	}
	// Crash dumps hold a previous student's process memory and stay readable by the shared UID.
	for _, p := range []string{"/var/lib/systemd/coredump", "/var/crash", "/var/lib/apport/coredump"} {
		p = m.path(p)
		if _, e := os.Lstat(p); os.IsNotExist(e) {
			continue
		}
		if e := safeDir(p, false); e != nil {
			failures = append(failures, e)
			continue
		}
		// Guest-owned entries go depth-first like scratch; root-owned dumps are matched by the UID in their name.
		for _, match := range [][]string{
			{"-mindepth", "1", "-uid", uid},
			{"-mindepth", "1", "-maxdepth", "1", "-type", "f", "-user", "0", "(", "-name", "core.*." + uid + ".????????????????????????????????.*", "-o", "-name", "*." + uid + ".crash", ")"},
		} {
			if _, e = m.cmd(ctx, "find", append([]string{p, "-xdev", "-depth"}, append(match, "-delete")...)...); e != nil {
				failures = append(failures, e)
			} else if v, e := m.cmd(ctx, "find", append([]string{p, "-xdev"}, append(match, "-print", "-quit")...)...); e != nil || v != "" {
				failures = append(failures, errors.New("guest crash dumps remain"))
			}
		}
	}
	// journald grants each UID read access to its own split journal files.
	journals, _ := filepath.Glob(m.path("/var/log/journal/*"))
	for _, d := range journals {
		if s, e := os.Lstat(d); e != nil || !s.IsDir() {
			continue
		}
		match := []string{d, "-xdev", "-mindepth", "1", "-maxdepth", "1", "-type", "f", "(", "-name", "user-" + uid + ".journal*", "-o", "-name", "user-" + uid + "@*", ")"}
		if _, e = m.cmd(ctx, "find", append(match, "-delete")...); e != nil {
			failures = append(failures, e)
		} else if v, e := m.cmd(ctx, "find", append(match, "-print", "-quit")...); e != nil || v != "" {
			failures = append(failures, errors.New("guest journal remains"))
		}
	}
	return errors.Join(failures...)
}
func (m *Runtime) Secure(ctx context.Context) error {
	var failures []error
	check := func(e error) {
		if e != nil {
			failures = append(failures, e)
		}
	}
	_, e := m.cmd(ctx, "passwd", "-l", "guest")
	check(e)
	locked, e := m.locked(ctx)
	check(e)
	if !locked {
		check(errors.New("guest lock unconfirmed"))
	}
	m.cmd(ctx, "loginctl", "disable-linger", "guest")
	check(m.clear("/var/lib/systemd/linger/guest"))
	if _, e = os.Lstat(m.path("/var/lib/systemd/linger/guest")); !os.IsNotExist(e) {
		check(errors.New("guest linger remains"))
	}
	check(m.kill(ctx))
	check(m.external(ctx))
	check(m.scratch(ctx))
	check(m.seal(ctx))
	return errors.Join(failures...)
}
func (m *Runtime) home(ctx context.Context) error {
	uid, e := m.uid(ctx)
	if e != nil {
		return e
	}
	gid, e := m.cmd(ctx, "id", "-g", "guest")
	if e != nil {
		return e
	}
	if _, e = strconv.Atoi(gid); e != nil {
		return e
	}
	mode, e := m.read("/etc/labgate/guest-home-mode", true)
	if e != nil || mode != "n" && mode != "y" {
		return errors.New("invalid home mode")
	}
	if e = m.external(ctx); e != nil {
		return e
	}
	if e = m.scratch(ctx); e != nil {
		return e
	}
	if e = m.seal(ctx); e != nil {
		return e
	}
	home := m.path("/home/guest")
	if mode == "n" {
		if _, e = m.cmd(ctx, "mount", "--types", "tmpfs", "--options", fmt.Sprintf("uid=%s,gid=%s,mode=0700,size=512M,nosuid,nodev", uid, gid), "tmpfs", home); e != nil {
			return e
		}
		fs, e := m.cmd(ctx, "findmnt", "-n", "-o", "FSTYPE", "--target", home)
		if e != nil || fs != "tmpfs" {
			return errors.New("tmpfs verification failed")
		}
	} else {
		u, _ := strconv.Atoi(uid)
		g, _ := strconv.Atoi(gid)
		if e = os.Chown(home, u, g); e != nil {
			return e
		}
		if e = os.Chmod(home, 0700); e != nil {
			return e
		}
	}
	p := filepath.Join(m.path("/run/user"), uid)
	if e = os.Mkdir(p, 0700); e != nil {
		return e
	}
	u, _ := strconv.Atoi(uid)
	g, _ := strconv.Atoi(gid)
	return os.Chown(p, u, g)
}
