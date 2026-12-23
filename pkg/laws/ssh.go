package laws

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path"
	"strconv"
	"strings"
)

type SSHKey struct {
	Name   string
	Key    string
	User   string
	Before []string
	After  []string
}

// Ensure - make sure the key is in the user's authorized_keys
func (k *SSHKey) Ensure(pretend bool) (Result, error) {
	if strings.TrimSpace(k.Key) == "" {
		return Result{}, fmt.Errorf("ssh key %s: key is empty", k.Name)
	}
	u, err := user.Lookup(k.User)
	if err != nil {
		var unknown user.UnknownUserError
		if pretend && errors.As(err, &unknown) {
			// the user may be created earlier in the same apply
			return changed("ssh key %s would be added for %s (user doesn't exist yet)", k.Name, k.User), nil
		}
		return Result{}, fmt.Errorf("ssh key %s: looking up user %s: %w", k.Name, k.User, err)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return Result{}, fmt.Errorf("ssh key %s: parsing uid: %w", k.Name, err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return Result{}, fmt.Errorf("ssh key %s: parsing gid: %w", k.Name, err)
	}
	userSSHDir := path.Join(u.HomeDir, ".ssh")
	authKeyPath := path.Join(userSSHDir, "authorized_keys")

	found, err := keyInFile(k.Key, authKeyPath)
	if err != nil {
		return Result{}, fmt.Errorf("ssh key %s: %w", k.Name, err)
	}
	if found {
		return unchanged("ssh key %s present for %s", k.Name, k.User), nil
	}
	if pretend {
		return changed("ssh key %s would be added for %s", k.Name, k.User), nil
	}

	if _, err := os.Stat(userSSHDir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(userSSHDir, 0o700); err != nil {
			return Result{}, fmt.Errorf("ssh key %s: creating %s: %w", k.Name, userSSHDir, err)
		}
		if err := os.Chown(userSSHDir, uid, gid); err != nil {
			return Result{}, fmt.Errorf("ssh key %s: chowning %s: %w", k.Name, userSSHDir, err)
		}
	} else if err != nil {
		return Result{}, fmt.Errorf("ssh key %s: %w", k.Name, err)
	}

	fw, err := os.OpenFile(authKeyPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return Result{}, fmt.Errorf("ssh key %s: opening %s: %w", k.Name, authKeyPath, err)
	}
	defer fw.Close()
	if _, err := fw.WriteString(k.Key + "\n"); err != nil {
		return Result{}, fmt.Errorf("ssh key %s: writing %s: %w", k.Name, authKeyPath, err)
	}
	if err := os.Chown(authKeyPath, uid, gid); err != nil {
		return Result{}, fmt.Errorf("ssh key %s: chowning %s: %w", k.Name, authKeyPath, err)
	}
	return changed("ssh key %s added for %s", k.Name, k.User), nil
}

// keyInFile reports whether an authorized_keys file contains key. A missing
// file simply doesn't contain it.
func keyInFile(key, file string) (bool, error) {
	fr, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer fr.Close()
	scanner := bufio.NewScanner(fr)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), key) {
			return true, nil
		}
	}
	return false, scanner.Err()
}
