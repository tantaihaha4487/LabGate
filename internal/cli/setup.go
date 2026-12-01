package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"golang.org/x/crypto/ssh"
	"labgate/internal/config"
	"labgate/internal/store"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func writeKey(path string, b *pem.Block) error {
	f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	return pem.Encode(f, b)
}
func SetupClient() error {
	old, _ := LoadConnection()
	v, e := Ask("Connect to LabGate", []Field{{Label: "Server address", Value: old.Origin}})
	if e != nil || v == nil {
		return e
	}
	if !config.Origin(v[0]) {
		return errors.New("Enter a canonical server origin, such as https://labgate.example.edu")
	}
	if !strings.HasPrefix(v[0], "https://") && v[0] != "http://localhost:3000" && !strings.HasPrefix(v[0], "http://127.0.0.1:") {
		return errors.New("Remote admin connections require HTTPS")
	}
	token := old.Token
	if old.Origin != v[0] {
		token = ""
	}
	return SaveConnection(Connection{v[0], token})
}

var serverAsk = Ask

func SetupServer(path string) error {
	path, e := filepath.Abs(path)
	if e != nil {
		return e
	}
	if e = setupDirectory(filepath.Dir(path), true); e != nil {
		return e
	}
	mode, group, e := setupConfigPermissions(path)
	if e != nil {
		return e
	}
	c, e := config.Load(path)
	if e != nil && !os.IsNotExist(e) {
		return e
	}
	fresh := os.IsNotExist(e)
	if fresh {
		c = config.Defaults()
		c.Database = "/var/lib/labgate-server/labgate.db"
		c.KeyPath = filepath.Join(filepath.Dir(path), "provisioner_key")
	}
	v, e := serverAsk("LabGate server setup — database migration is separate", []Field{{"Public server origin", c.Origin, false}, {"Listen address", c.Listen, false}, {"Google client ID", c.GoogleID, false}, {"Google client secret", c.GoogleSecret, true}, {"Administrator emails (comma-separated)", strings.Join(c.Admins, ","), false}, {"SQLite database path", c.Database, false}, {"Guest password length", strconv.Itoa(c.PasswordLength), false}, {"Login grace period (minutes)", fmt.Sprint(c.TTLMinutes), false}, {"Institutional email domain", c.Domain, false}})
	if e != nil || v == nil {
		return e
	}
	c.Domain = v[8]
	c.Origin = v[0]
	c.Listen = v[1]
	c.GoogleID = v[2]
	c.GoogleSecret = v[3]
	c.Admins = nil
	for _, email := range strings.Split(v[4], ",") {
		c.Admins = append(c.Admins, strings.ToLower(strings.TrimSpace(email)))
	}
	c.Database = v[5]
	c.PasswordLength, e = strconv.Atoi(v[6])
	if e != nil {
		return e
	}
	c.TTLMinutes, e = strconv.ParseFloat(v[7], 64)
	if e != nil {
		return e
	}
	if fresh {
		c.RegistrationSecret = store.Random(32)
		c.CronSecret = store.Random(32)
		if _, e = os.Lstat(c.KeyPath); os.IsNotExist(e) {
			_, key, e := ed25519.GenerateKey(rand.Reader)
			if e != nil {
				return e
			}
			block, e := ssh.MarshalPrivateKey(key, "")
			if e != nil {
				return e
			}
			if e = writeKey(c.KeyPath, block); e != nil {
				return e
			}
		}
	}
	if !filepath.IsAbs(c.KeyPath) || filepath.Clean(c.KeyPath) != c.KeyPath {
		return errors.New("provisioner key must use a clean absolute path")
	}
	if e = setupDirectory(filepath.Dir(c.KeyPath), false); e != nil {
		return e
	}
	if e = c.Validate(); e != nil {
		return e
	}
	key, e := os.ReadFile(c.KeyPath)
	if e != nil {
		return e
	}
	signer, e := ssh.ParsePrivateKey(key)
	if e != nil {
		return e
	}
	if e = writeSetupFile(c.KeyPath+".pub", ssh.MarshalAuthorizedKey(signer.PublicKey()), 0644, -1); e != nil {
		return e
	}
	encoded, e := json.MarshalIndent(c, "", "  ")
	if e != nil {
		return e
	}
	if e = writeSetupFile(path, append(encoded, '\n'), mode, group); e != nil {
		return e
	}
	fmt.Println("Configuration saved. Check database readiness as the server user with labgate check.")
	return nil
}

func setupDirectory(path string, create bool) error {
	if os.Geteuid() != 0 {
		if create {
			return os.MkdirAll(path, 0700)
		}
		return nil
	}
	return checkSetupDirectory(path, create, false)
}

func checkSetupDirectory(path string, create, ancestor bool) error {
	parent := filepath.Dir(path)
	if parent != path {
		if err := checkSetupDirectory(parent, create, true); err != nil {
			return err
		}
	}
	info, err := os.Lstat(path)
	if create && os.IsNotExist(err) {
		if err = os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
			return err
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return err
	}
	stickyAncestor := ancestor && info.Mode()&os.ModeSticky != 0
	if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 && !stickyAncestor {
		return fmt.Errorf("server setup directory %s must be root-owned and not writable by other users", path)
	}
	return nil
}

func setupConfigPermissions(path string) (os.FileMode, int, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return 0600, -1, nil
	}
	if err != nil {
		return 0, -1, err
	}
	stat := info.Sys().(*syscall.Stat_t)
	mode := info.Mode().Perm()
	if !info.Mode().IsRegular() || stat.Uid != uint32(os.Geteuid()) || mode != 0600 && mode != 0640 {
		return 0, -1, errors.New("server configuration must be a private regular file owned by the setup user; use the updated installer to adopt a legacy system service configuration")
	}
	group := -1
	if os.Geteuid() == 0 {
		group = int(stat.Gid)
	}
	return mode, group, nil
}

// A rename in the trusted directory replaces a link entry without opening its target.
func writeSetupFile(path string, data []byte, mode os.FileMode, group int) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".labgate-setup-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if group >= 0 {
		if err = f.Chown(-1, group); err != nil {
			return err
		}
	}
	if err = f.Chmod(mode); err != nil {
		return err
	}
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
