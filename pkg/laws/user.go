// Copyright © 2020 Iggy <iggy@theiggy.com>
// All rights reserved.
//
// Redistribution and use in source and binary forms, with or without
// modification, are permitted provided that the following conditions are met:
//
//  1. Redistributions of source code must retain the above copyright notice,
//     this list of conditions and the following disclaimer.
//
//  2. Redistributions in binary form must reproduce the above copyright notice,
//     this list of conditions and the following disclaimer in the documentation
//     and/or other materials provided with the distribution.
//
//  3. Neither the name of the copyright holder nor the names of its contributors
//     may be used to endorse or promote products derived from this software
//     without specific prior written permission.
//
// THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
// AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
// IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE
// ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT HOLDER OR CONTRIBUTORS BE
// LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR
// CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF
// SUBSTITUTE GOODS OR SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS
// INTERRUPTION) HOWEVER CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN
// CONTRACT, STRICT LIABILITY, OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE)
// ARISING IN ANY WAY OUT OF THE USE OF THIS SOFTWARE, EVEN IF ADVISED OF THE
// POSSIBILITY OF SUCH DAMAGE.

// Package laws - Laws describe the state of the system
package laws

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"

	"github.com/iggy/govern/pkg/facts"
	"github.com/rs/zerolog/log"
)

// User - a user the system should have
type User struct {
	// Name           string   ``                       // the user's name
	UID            uint64   `yaml:",omitempty"`      // the user's UID, uint64 matches
	GID            uint64   `yaml:",omitempty"`      // The primary group ID
	Fullname       string   ``                       // part of the GECOS string
	Password       string   ``                       // the encrypted password
	HomeDir        string   ``                       // the user's $HOME
	Shell          string   ``                       // the system shell
	System         bool     ``                       // whether this is a system user or not
	Exists         bool     ``                       // Whether the user should exist on the system or not
	ExtraGroups    []string `yaml:"extra_groups"`    // required extra group names
	OptionalGroups []string `yaml:"optional_groups"` // if these groups exist already, add the user to them, otherwise ignore
	// CommonFields            //`yaml:",inline"` // CommonFields `yaml:"commonfields,inline"` // fields that are supported for everything, mostly dep related
	Name   string
	Before []string
	After  []string

	// TODO *Groups ^ should be array and should be expanded out below
}

// UnmarshalYAML - This fills in default values if they aren't specified
func (u *User) UnmarshalYAML(unmarshal func(interface{}) error) error {
	u.UID = ^uint64(0) // effectively -1, but go does math different than C
	u.GID = ^uint64(0) // see https://blog.golang.org/constants

	type rawUser User
	if err := unmarshal((*rawUser)(u)); err != nil {
		log.Error().Err(err).Msg("failed to decode yaml")
		return err
	}
	log.Trace().Interface("user", u).Msg("what's in the box?!?!")

	return nil
}

// GetPassword - Get the password for the user
// Common internet wisdom says I should be talking to pam, but Alpine doesn't use pam
func (u *User) GetPassword() (string, error) {
	shadowFile, err := os.Open("/etc/shadow")
	if err != nil {
		return "", fmt.Errorf("opening shadow file: %w", err)
	}
	defer shadowFile.Close()

	passwd := ""
	scanner := bufio.NewScanner(shadowFile)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, u.Name+":") {
			passwd = strings.Split(line, ":")[1]
		}
	}
	if err = scanner.Err(); err != nil {
		return "", fmt.Errorf("reading shadow file: %w", err)
	}

	return passwd, nil
}

// Create - create the user
func (u *User) Create() error {
	var cmd *exec.Cmd
	var stdOut bytes.Buffer
	var stdErr bytes.Buffer

	log.Debug().Msg("Creating user")

	switch facts.Facts.Distro.Family {
	case "alpine":
		log.Debug().Msg("on Alpine, using adduser")
		// TODO handle optionalgroups, extragroups, system, password
		// adduser expects the group to be a name not a gid
		group, err := user.LookupGroupId(fmt.Sprintf("%d", u.GID))
		if err != nil {
			return fmt.Errorf("looking up group name for gid %d: %w", u.GID, err)
		}
		args := []string{
			"-u", fmt.Sprintf("%d", u.UID),
			"-s", u.Shell,
			"-G", group.Name,
			"-D",
			"-g", u.Fullname,
			"-h", u.HomeDir,
			u.Name,
		}
		cmd = exec.Command("adduser", args...)
	case "debian":
		log.Debug().Msg("on a debian based system, using useradd")
		args := []string{
			"-u", fmt.Sprintf("%d", u.UID),
			"-s", u.Shell,
			"-g", fmt.Sprintf("%d", u.GID),
			"-c", u.Fullname,
			"-d", u.HomeDir,
			"-p", u.Password,
			u.Name,
		}
		cmd = exec.Command("useradd", args...)
	default:
		return fmt.Errorf("don't know how to create users on distro family %q", facts.Facts.Distro.Family)
	}
	log.Debug().Strs("args", cmd.Args).Msg("calling add user command with args")
	cmd.Stdout = &stdOut
	cmd.Stderr = &stdErr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s failed: %w: %s", cmd.Args[0], err, strings.TrimSpace(stdErr.String()))
	}
	log.Debug().Str("stdout", stdOut.String()).Str("stderr", stdErr.String()).Msg("add user command output")
	return nil
}

// Ensure - ensure the user exists, if not create it
func (u *User) Ensure(pretend bool) (Result, error) {
	log.Trace().Interface("user", u).Msgf("ensuring user: %s (%d:%d)", u.Name, u.UID, u.GID)
	eu, err := user.Lookup(u.Name)
	if err != nil {
		var unknown user.UnknownUserError
		if !errors.As(err, &unknown) {
			return Result{}, fmt.Errorf("user %s: lookup: %w", u.Name, err)
		}
		if pretend {
			return changed("user %s would be created", u.Name), nil
		}
		if err := u.Create(); err != nil {
			return Result{}, fmt.Errorf("user %s: %w", u.Name, err)
		}
		return changed("user %s created", u.Name), nil
	}

	// The user exists. Modifying existing users isn't implemented yet, so
	// report any drift rather than silently claiming success.
	var drift []string
	if u.UID != ^uint64(0) && eu.Uid != strconv.FormatUint(u.UID, 10) {
		drift = append(drift, fmt.Sprintf("uid %s != %d", eu.Uid, u.UID))
	}
	if u.GID != ^uint64(0) && eu.Gid != strconv.FormatUint(u.GID, 10) {
		drift = append(drift, fmt.Sprintf("gid %s != %d", eu.Gid, u.GID))
	}
	if u.HomeDir != "" && strings.TrimSpace(eu.HomeDir) != strings.TrimSpace(u.HomeDir) {
		drift = append(drift, fmt.Sprintf("home %s != %s", eu.HomeDir, u.HomeDir))
	}
	if u.Fullname != "" && eu.Name != u.Fullname {
		drift = append(drift, fmt.Sprintf("fullname %q != %q", eu.Name, u.Fullname))
	}
	if u.Password != "" {
		pwd, err := u.GetPassword()
		if err != nil {
			return Result{}, fmt.Errorf("user %s: %w", u.Name, err)
		}
		if pwd != u.Password {
			drift = append(drift, "password differs")
		}
	}
	// system field is only interesting when creating new users
	if len(drift) > 0 {
		log.Warn().Str("user", u.Name).Strs("drift", drift).Msg("user exists but differs; modifying users is not implemented yet")
		return unchanged("user %s exists but differs (not corrected): %s", u.Name, strings.Join(drift, ", ")), nil
	}
	return unchanged("user %s exists", u.Name), nil
}

// Group - a group the system should have
type Group struct {
	// Name   string
	GID    uint64
	System bool
	// CommonFields
	Name   string
	Before []string
	After  []string
}

// Ensure - check if the group exists
func (g *Group) Ensure(pretend bool) (Result, error) {
	log.Trace().Msgf("Group.Ensure(): %s", g.Name)
	grp, err := user.LookupGroup(g.Name)
	if err != nil {
		var unknown user.UnknownGroupError
		if !errors.As(err, &unknown) {
			return Result{}, fmt.Errorf("group %s: lookup: %w", g.Name, err)
		}
		if pretend {
			return changed("group %s would be created", g.Name), nil
		}
		if err := g.Create(); err != nil {
			return Result{}, fmt.Errorf("group %s: %w", g.Name, err)
		}
		return changed("group %s created", g.Name), nil
	}
	if grp.Gid != fmt.Sprintf("%d", g.GID) {
		log.Warn().Str("group", g.Name).Str("gid", grp.Gid).Uint64("wanted", g.GID).Msg("group exists but GID differs; modifying groups is not implemented yet")
		return unchanged("group %s exists but gid %s != %d (not corrected)", g.Name, grp.Gid, g.GID), nil
	}
	return unchanged("group %s exists", g.Name), nil
}

// Create - create a group
func (g *Group) Create() error {
	var stdOut bytes.Buffer
	var stdErr bytes.Buffer
	var cmd *exec.Cmd

	log.Trace().Msgf("Group.Create(): %s", g.Name)
	switch facts.Facts.Distro.Family {
	case "alpine":
		args := []string{"-g", fmt.Sprintf("%d", g.GID)}
		if g.System {
			args = append(args, "-S")
		}
		cmd = exec.Command("addgroup", append(args, g.Name)...)
	case "debian":
		args := []string{"-g", fmt.Sprintf("%d", g.GID)}
		if g.System {
			args = append(args, "-r")
		}
		cmd = exec.Command("groupadd", append(args, g.Name)...)
	default:
		return fmt.Errorf("don't know how to create groups on distro family %q", facts.Facts.Distro.Family)
	}
	log.Debug().Strs("args", cmd.Args).Msg("calling add group command with args")

	cmd.Stdout = &stdOut
	cmd.Stderr = &stdErr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s failed: %w: %s", cmd.Args[0], err, strings.TrimSpace(stdErr.String()))
	}
	log.Debug().
		Str("stdout", stdOut.String()).
		Str("stderr", stdErr.String()).
		Msg("add group command output")

	return nil
}
