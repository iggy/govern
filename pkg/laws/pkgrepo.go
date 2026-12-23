// Copyright © 2020 Iggy <iggy@theiggy.com>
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
	"bufio"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/iggy/govern/pkg/facts"
	"github.com/rs/zerolog/log"
)

// PackageRepo describes a package repository
type PackageRepo struct {
	// Name     string
	Key      string `yaml:"key"` // (gpg|etc) key to fetch and load into the system store
	Contents string // the repo URL usually
	// CommonFields
	Name   string // unique identifier, not used in the actual repo
	State  string // "present" or "absent" - set by parser based on yaml structure
	Before []string
	After  []string
}

// UnmarshalYAML implements the Unmarshaler interface
func (r *PackageRepo) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type rawPackageRepo PackageRepo
	if err := unmarshal((*rawPackageRepo)(r)); err != nil {
		log.Error().Err(err).Msg("failed to decode yaml")
		return err
	}
	return nil
}

// Ensure - make sure the package repo is present or absent as requested
func (r *PackageRepo) Ensure(pretend bool) (Result, error) {
	switch facts.Facts.Distro.Family {
	case "alpine":
		return r.ensureAlpine(pretend)
	default:
		// TODO debian: add-apt-repository or a sources.list.d file + key
		return Result{}, fmt.Errorf("package repo %s: not supported on distro family %q", r.Name, facts.Facts.Distro.Family)
	}
}

func (r *PackageRepo) ensureAlpine(pretend bool) (Result, error) {
	const reposFile = "/etc/apk/repositories"
	present, err := lineInFile(r.Contents, reposFile)
	if err != nil {
		return Result{}, fmt.Errorf("package repo %s: checking %s: %w", r.Name, reposFile, err)
	}

	if r.State == "absent" {
		if !present {
			return unchanged("package repo %s already absent", r.Name), nil
		}
		if pretend {
			return changed("package repo %s would be removed", r.Name), nil
		}
		if err := removeLineFromFile(r.Contents, reposFile); err != nil {
			return Result{}, fmt.Errorf("package repo %s: %w", r.Name, err)
		}
		// TODO run update after removing repo
		return changed("package repo %s removed", r.Name), nil
	}

	if present {
		return unchanged("package repo %s already present", r.Name), nil
	}
	if pretend {
		return changed("package repo %s would be added", r.Name), nil
	}
	if r.Key == "" {
		return Result{}, fmt.Errorf("package repo %s: key isn't set", r.Name)
	}
	// TODO should we check if the key exists already?
	resp, err := http.Get(r.Key)
	if err != nil {
		return Result{}, fmt.Errorf("package repo %s: fetching key: %w", r.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode > 299 {
		return Result{}, fmt.Errorf("package repo %s: fetching key: HTTP %d", r.Name, resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Result{}, fmt.Errorf("package repo %s: reading key: %w", r.Name, err)
	}
	keyPath := path.Join("/etc/apk/keys", path.Base(r.Key))
	if err := os.WriteFile(keyPath, body, 0o644); err != nil {
		return Result{}, fmt.Errorf("package repo %s: writing key: %w", r.Name, err)
	}

	ear, err := os.OpenFile(reposFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return Result{}, fmt.Errorf("package repo %s: opening %s: %w", r.Name, reposFile, err)
	}
	defer ear.Close()
	if _, err := ear.WriteString(r.Contents + "\n"); err != nil {
		return Result{}, fmt.Errorf("package repo %s: writing %s: %w", r.Name, reposFile, err)
	}
	// TODO run update after adding repo
	return changed("package repo %s added", r.Name), nil
}

func removeLineFromFile(line, file string) error {
	f, err := os.Open(file)
	if err != nil {
		log.Error().Err(err).Str("file", file).Str("line", line).Msg("failed to open file for reading")
		return err
	}

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if scanner.Text() != line {
			lines = append(lines, scanner.Text())
		}
	}
	f.Close()

	if err := scanner.Err(); err != nil {
		log.Error().Err(err).Str("file", file).Msg("failed to scan file")
		return err
	}

	// Write back the file without the removed line
	content := strings.Join(lines, "\n")
	if len(lines) > 0 {
		content += "\n"
	}
	err = os.WriteFile(file, []byte(content), 0644)
	if err != nil {
		log.Error().Err(err).Str("file", file).Msg("failed to write file")
		return err
	}

	return nil
}

func lineInFile(line, file string) (bool, error) {
	f, err := os.Open(file)
	if err != nil {
		return false, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if scanner.Text() == line {
			return true, nil
		}
	}
	return false, nil
}
