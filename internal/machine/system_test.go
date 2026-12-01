package machine

import (
	"context"
	"fmt"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeCleanupInventories(t *testing.T, m *Runtime) {
	t.Helper()
	for name, contents := range map[string]string{
		"/proc/self/mountinfo": "1 0 0:1 / / rw - tmpfs tmpfs rw\n",
		"/proc/sysvipc/msg":    "key msqid perms cbytes qnum lspid lrpid uid gid cuid cgid stime rtime ctime\n",
		"/proc/sysvipc/sem":    "key semid perms nsems uid gid cuid cgid otime ctime\n",
		"/proc/sysvipc/shm":    "key shmid perms size cpid lpid nattch uid gid cuid cgid atime dtime ctime rss swap\n",
	} {
		p := m.path(name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGuestMountInventoryUsesExactHome(t *testing.T) {
	mountinfo := "2 1 0:2 / /home/guest rw - tmpfs tmpfs rw\n" +
		`3 2 0:3 / /home/guest/project\040files/résumé draft rw - fuse data rw` + "\n" +
		"4 1 0:4 / /home/guest-backup rw - tmpfs tmpfs rw\n" +
		"5 1 0:5 / /home/other rw - tmpfs tmpfs rw\n"
	got, err := guestMounts(context.Background(), strings.NewReader(mountinfo), "/home/guest")
	want := []string{"/home/guest/project files/résumé draft", "/home/guest"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("guest mount inventory = %q, %v", got, err)
	}
}

func TestGuestMountParentOpensOnlyRealDirectories(t *testing.T) {
	root := t.TempDir()
	realDir := filepath.Join(root, "nested")
	if err := os.Mkdir(realDir, 0700); err != nil {
		t.Fatal(err)
	}
	fd, err := openMountParent(filepath.Join(realDir, "mount"))
	if err != nil {
		t.Fatal(err)
	}
	unix.Close(fd)
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(realDir, alias); err != nil {
		t.Fatal(err)
	}
	if fd, err := openMountParent(filepath.Join(alias, "mount")); err == nil {
		unix.Close(fd)
		t.Fatal("opened a symlink as mount parent")
	}
}

type ipcBatchRunner struct {
	t          *testing.T
	inv        string
	remaining  string
	args       []string
	batchSizes []int
}

func (r *ipcBatchRunner) Command(_ context.Context, _ string, name string, args ...string) (string, error) {
	r.t.Helper()
	if filepath.Base(name) != "ipcrm" {
		r.t.Fatalf("unexpected cleanup command %q", name)
	}
	r.args = append(r.args, args...)
	r.batchSizes = append(r.batchSizes, len(args)/2)
	if len(r.batchSizes) == 2 {
		if err := os.WriteFile(r.inv+".next", []byte(r.remaining), 0600); err != nil {
			return "", err
		}
		return "", os.Rename(r.inv+".next", r.inv)
	}
	return "", nil
}

func TestGuestIPCCleanupBatchesOnlyMatchingOwnerOrCreator(t *testing.T) {
	root := t.TempDir()
	const header = "key semid perms nsems uid gid cuid cgid otime ctime\n"
	const other = "0 1 600 1 1002 1002 1002 1002 0 0\n"
	runner := &ipcBatchRunner{t: t, remaining: header + other}
	m := New(root, runner)
	writeCleanupInventories(t, m)
	runner.inv = m.path("/proc/sysvipc/sem")
	var inventory strings.Builder
	inventory.WriteString(header + other)
	var wantArgs []string
	for id := 100; id < 400; id++ {
		owner, creator := 1001, 1002
		if id%2 == 0 {
			owner, creator = creator, owner
		}
		fmt.Fprintf(&inventory, "0 %d 600 1 %d 1002 %d 1002 0 0\n", id, owner, creator)
		wantArgs = append(wantArgs, "-s", fmt.Sprint(id))
	}
	if err := os.WriteFile(runner.inv, []byte(inventory.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.clearGuestIPC(context.Background(), "1001", "sem", "semid", "-s"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(runner.args, wantArgs) || !reflect.DeepEqual(runner.batchSizes, []int{256, 44}) {
		t.Fatalf("unexpected removal targets or batch sizes %v", runner.batchSizes)
	}
}
