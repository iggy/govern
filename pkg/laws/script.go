// Copyright © 2023 Iggy <iggy@theiggy.com>
// All rights reserved.
//
// Redistribution and use in source and binary forms, with or without
// modification, are permitted provided that the following conditions are met:
//
// 1. Redistributions of source code must retain the above copyright notice,
//    this list of conditions and the following disclaimer.
//
// 2. Redistributions in binary form must reproduce the above copyright notice,
//    this list of conditions and the following disclaimer in the documentation
//    and/or other materials provided with the distribution.
//
// 3. Neither the name of the copyright holder nor the names of its contributors
//    may be used to endorse or promote products derived from this software
//    without specific prior written permission.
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

package laws

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/rs/zerolog/log"
)

// Script is a script to run
type Script struct {
	// Name       string
	Shell      string
	Script     string
	Env        []string
	Args       []string
	WorkingDir string
	Creates    []string
	RunAs      string
	// CommonFields
	Name   string
	Before []string
	After  []string
}

// UnmarshalYAML implements the Unmarshaler interface.
func (s *Script) UnmarshalYAML(unmarshal func(interface{}) error) error {
	s.Shell = "/bin/sh"

	type rawScript Script
	if err := unmarshal((*rawScript)(s)); err != nil {
		log.Error().Err(err).Msg("failed to decode yaml")
		return err
	}

	return nil
}

// Ensure - satisfy the Law interface. The script's "desired state" is simply
// that it has been run (or that one of its `creates` paths exists).
func (s *Script) Ensure(pretend bool) (Result, error) {
	for _, crts := range s.Creates {
		if _, err := os.Stat(crts); err == nil {
			return unchanged("script %s skipped: %s exists", s.Name, crts), nil
		}
	}
	if pretend {
		return changed("script %s would run", s.Name), nil
	}
	if err := s.Run(); err != nil {
		return Result{}, fmt.Errorf("script %s: %w", s.Name, err)
	}
	return changed("script %s ran", s.Name), nil
}

// Run - run the script unconditionally
func (s *Script) Run() error {
	log.Debug().Str("script", s.Script).Str("shell", s.Shell).Interface("s", s).Msg("Running script")

	// `script` may be a URL (downloaded, then run as a file), a path to an
	// existing file (run as a file), or an inline body (run with `-c`).
	var shellArgs []string
	switch {
	case isScriptURL(s.Script):
		log.Debug().Str("script", s.Script).Msg("script is a URL")
		tmp, err := downloadScript(strings.TrimSpace(s.Script))
		if err != nil {
			return err
		}
		defer os.Remove(tmp)
		shellArgs = append([]string{tmp}, s.Args...)
	case isScriptFile(s.Script):
		shellArgs = append([]string{s.Script}, s.Args...)
	default:
		// with -c, the next argument is $0, then $1...
		shellArgs = append([]string{"-c", s.Script, s.Name}, s.Args...)
	}

	var stdOut, stdErr bytes.Buffer
	cmd := exec.Command(s.Shell, shellArgs...)
	cmd.Stdout = &stdOut
	cmd.Stderr = &stdErr
	cmd.Dir = s.WorkingDir
	if len(s.Env) > 0 {
		cmd.Env = append(os.Environ(), s.Env...)
	}

	if s.RunAs != "" {
		uidStr, gidStr, ok := strings.Cut(s.RunAs, ":")
		if !ok {
			return fmt.Errorf("run_as %q must be uid:gid", s.RunAs)
		}
		uid, err := strconv.ParseUint(uidStr, 10, 32)
		if err != nil {
			return fmt.Errorf("run_as uid: %w", err)
		}
		gid, err := strconv.ParseUint(gidStr, 10, 32)
		if err != nil {
			return fmt.Errorf("run_as gid: %w", err)
		}
		cmd.SysProcAttr = &unix.SysProcAttr{
			Credential: &syscall.Credential{
				Uid: uint32(uid),
				Gid: uint32(gid),
			},
		}
	}

	err := cmd.Run()
	log.Debug().Str("stdOut", stdOut.String()).Str("stdErr", stdErr.String()).Str("script", s.Name).Msg("script output")
	if err != nil {
		return fmt.Errorf("running script: %w: %s", err, strings.TrimSpace(stdErr.String()))
	}
	return nil
}

func isScriptURL(script string) bool {
	u, err := url.ParseRequestURI(strings.TrimSpace(script))
	return err == nil && (u.Scheme == "http" || u.Scheme == "https")
}

func isScriptFile(script string) bool {
	if strings.ContainsAny(script, "\n") {
		return false
	}
	fi, err := os.Stat(script)
	return err == nil && fi.Mode().IsRegular()
}

// downloadScript fetches a script URL into a temp file and returns its path.
func downloadScript(scriptURL string) (string, error) {
	resp, err := http.Get(scriptURL)
	if err != nil {
		return "", fmt.Errorf("downloading script: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode > 299 {
		return "", fmt.Errorf("downloading script: HTTP %d", resp.StatusCode)
	}
	out, err := os.CreateTemp("", "govern-script-*.sh")
	if err != nil {
		return "", fmt.Errorf("creating temp file for script: %w", err)
	}
	defer out.Close()
	size, err := io.Copy(out, resp.Body)
	if err != nil {
		os.Remove(out.Name())
		return "", fmt.Errorf("downloading script: %w", err)
	}
	log.Debug().Int64("size", size).Msg("downloaded script")
	return out.Name(), nil
}
