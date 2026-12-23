package laws

import (
	"bytes"
	"fmt"
	"os"

	"github.com/rs/zerolog/log"
)

// Mount is a mount point
type Mount struct {
	// Name       string
	Spec       string
	MountPoint string `yaml:"mount_point"`
	Type       string
	Options    string
	Freq       int64
	Pass       int64
	Present    bool

	// CommonFields
	Name   string
	Before []string
	After  []string
}
type AbsentMount struct {
	// Name       string
	Spec       string
	MountPoint string `yaml:"mount_point"`
	Type       string
	Options    string
	Freq       int64
	Pass       int64

	// CommonFields
	Name   string
	Before []string
	After  []string
}

// UnmarshalYAML implements the Unmarshaler interface
func (m *Mount) UnmarshalYAML(unmarshal func(interface{}) error) error {
	m.Freq = 0
	m.Pass = 0
	m.Options = "defaults"
	m.Present = true

	type rawMount Mount
	if err := unmarshal((*rawMount)(m)); err != nil {
		log.Error().Err(err).Msg("failed to decode yaml")
		return err
	}
	return nil
}

func (m *AbsentMount) UnmarshalYAML(unmarshal func(interface{}) error) error {
	m.Freq = 0
	m.Pass = 0
	m.Options = "defaults"

	type rawMount AbsentMount
	if err := unmarshal((*rawMount)(m)); err != nil {
		log.Error().Err(err).Msg("failed to decode yaml")
		return err
	}
	return nil
}

// Ensure - ensure mount is setup
// TODO
//
//	should probably mark fstab as managed by govern
//	create mountpoint if it doesn't exist
func (m *Mount) Ensure(pretend bool) (Result, error) {
	exists, err := m.Exists()
	if err != nil {
		return Result{}, fmt.Errorf("mount %s: %w", m.MountPoint, err)
	}
	if !m.Present {
		if !exists {
			return unchanged("mount %s absent", m.MountPoint), nil
		}
		return Result{}, fmt.Errorf("mount %s: present: false is not implemented yet (use mounts.absent)", m.MountPoint)
	}
	if exists {
		return unchanged("mount %s already in fstab", m.MountPoint), nil
	}
	if pretend {
		return changed("mount %s (%s) would be added to fstab", m.MountPoint, m.Spec), nil
	}
	// TODO make the dir
	fstabLine := fmt.Sprintf("%s\t%s\t%s\t%s\t%d %d\n", m.Spec, m.MountPoint, m.Type, m.Options, m.Freq, m.Pass)
	f, err := os.OpenFile("/etc/fstab", os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return Result{}, fmt.Errorf("mount %s: opening fstab: %w", m.MountPoint, err)
	}
	defer f.Close()
	if _, err := f.WriteString(fstabLine); err != nil {
		return Result{}, fmt.Errorf("mount %s: writing fstab: %w", m.MountPoint, err)
	}
	return changed("mount %s (%s) added to fstab", m.MountPoint, m.Spec), nil
}

// Ensure - ensure the mount is not configured
func (m *AbsentMount) Ensure(pretend bool) (Result, error) {
	exists, err := m.Exists()
	if err != nil {
		return Result{}, fmt.Errorf("mount %s: %w", m.MountPoint, err)
	}
	if !exists {
		return unchanged("mount %s absent", m.MountPoint), nil
	}
	if pretend {
		return changed("mount %s (%s) would be removed from fstab", m.MountPoint, m.Spec), nil
	}
	// TODO remove the fstab entry (and unmount?)
	return Result{}, fmt.Errorf("mount %s: removing mounts is not implemented yet", m.MountPoint)
}

// Exists - check if mountpoint exists
func (m *Mount) Exists() (bool, error) {
	return _exists(m.Spec)
}
func (m *AbsentMount) Exists() (bool, error) {
	return _exists(m.Spec)
}

func _exists(spec string) (bool, error) {
	lines, err := os.ReadFile("/etc/fstab")
	if err != nil {
		log.Debug().Err(err).Msg("failed to read fstab")
		return false, err
	}
	// for _, l := range lines {
	// 	log.Trace().Str("line", l).Msg("")
	// }
	log.Trace().Bytes("lines", lines).Str("spec", spec).Msg("checking if mountpoint exists")
	if bytes.Contains(lines, []byte(spec)) {
		return true, nil
	}
	return false, nil
}
