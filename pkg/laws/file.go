// Copyright © 2023 Iggy <iggy@theiggy.com>
//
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

// TODO
// * file::patch
// * file::symlink/hardlink
// * file::touch

package laws

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
)

// // File represents a file in the filesystem
//
//	type File struct {
//		Templates []Template
//		Inserts   []Insert
//		Changes   []Change
//	}

// FileCommon - fields shared by all file laws. This is exported (despite being
// embedded) because goccy/go-yaml refuses to set an inline-embedded field whose
// type is unexported ("cannot set embedded type as unexported field").
type FileCommon struct {
	Name    string `yaml:"name"`
	Before  []string
	After   []string
	MakeDir bool        `yaml:"make_dir"` // make the parent dir
	User    string      // user/uid owner of the file
	Group   string      // group/gid owner of the file
	Mode    fs.FileMode // file mode TODO maybe default to 400?
	Backup  bool        // whether to backup the file before changing

}

type FileTemplate struct {
	FileCommon `yaml:",inline"`
	// Name         string      // file path
	// MakeDir      bool        `yaml:"make_dir"` // make the parent dir
	// User         string      // user/uid owner of the file
	// Group        string      // group/gid owner of the file
	// Mode         fs.FileMode // file mode TODO maybe default to 400?
	Text         string // text template
	TemplatePath string `yaml:"template_path"` // path to a template file, relative to laws dir or absolute
	// Backup       bool        // whether to backup the file before changing

	// CommonFields
	// Name   string
	// Before []string
	// After  []string
}
type FileInsert struct {
	FileCommon `yaml:",inline"`
	// Name       string
	// MakeDir    bool `yaml:"make_dir"` // make the parent dir
	AfterLine  string `yaml:"after_line"`
	BeforeLine string `yaml:"before_line"`
	LineNum    int64  `yaml:"line_num"`
	Text       string

	// CommonFields
	// Name   string
	// Before []string
	// After  []string
}

type FileChange struct {
	FileCommon `yaml:",inline"`
	Search     string   `yaml:"search"`            // line to search for
	Replace    string   `yaml:"replace,omitempty"` // line to replace with
	Done       string   `yaml:"done"`
	If         []string // should probably convert this into some template logic

	// Name    string `yaml:"name"`
	// MakeDir bool     `yaml:"make_dir"`          // make the parent dir
	// CommonFields
	// Name   string
	// Before []string
	// After  []string
}

type FileLink struct {
	FileCommon `yaml:",inline"`
	Target     string `yaml:"target"` // the target of the link
	Symbolic   bool   `yaml:"symbolic"`
}

// FileOwner
//
// func (f *File) UnmarshalYAML(value *yaml.Node) error {
//     log.Trace().Msg("file unmarshall yaml")
//     return nil
// }

func (f *FileTemplate) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type rawFileTemplate FileTemplate
	if err := unmarshal((*rawFileTemplate)(f)); err != nil {
		log.Error().Err(err).Msg("failed to decode yaml")
		return err
	}
	log.Trace().Interface("f", f).Msg("what's in the box?!?!")
	return nil
}

// Ensure ensures that the file exists with the correct contents
func (f *FileTemplate) Ensure(pretend bool) (Result, error) {
	log.Trace().Interface("File", f).Msg("file ensure")

	if f.Name == "" {
		return Result{}, fmt.Errorf("file template name not set")
	}

	// TemplatePath is resolved into Text during ParseFiles; if it's still set
	// but Text is empty, parsing was bypassed or the resolution failed.
	if f.TemplatePath != "" && f.Text == "" {
		return Result{}, fmt.Errorf("file template %q: template_path %q was not resolved; ensure ParseFiles ran successfully", f.Name, f.TemplatePath)
	}

	existing, err := os.ReadFile(f.Name)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Result{}, fmt.Errorf("file %s: reading: %w", f.Name, err)
	}

	mode := f.Mode
	if mode == 0 {
		mode = 0o644
		if fi, err := os.Stat(f.Name); err == nil {
			mode = fi.Mode().Perm() // keep the existing mode when none is configured
		}
	}
	contentOK := exists && string(existing) == f.Text
	modeOK := true
	if exists && f.Mode != 0 {
		fi, err := os.Stat(f.Name)
		if err != nil {
			return Result{}, fmt.Errorf("file %s: %w", f.Name, err)
		}
		modeOK = fi.Mode().Perm() == f.Mode.Perm()
	}
	if contentOK && modeOK {
		return unchanged("file %s up to date", f.Name), nil
	}

	what := "updated"
	if !exists {
		what = "created"
	} else if contentOK {
		what = "mode changed"
	}
	if pretend {
		return changed("file %s would be %s", f.Name, what), nil
	}

	if f.MakeDir {
		if err := os.MkdirAll(path.Dir(f.Name), 0o755); err != nil {
			return Result{}, fmt.Errorf("file %s: making parent dir: %w", f.Name, err)
		}
	}
	if f.Backup && exists && !contentOK {
		if err := os.WriteFile(f.Name+".bak", existing, mode); err != nil {
			return Result{}, fmt.Errorf("file %s: backing up: %w", f.Name, err)
		}
	}
	if !contentOK {
		if err := os.WriteFile(f.Name, []byte(f.Text), mode); err != nil {
			return Result{}, fmt.Errorf("file %s: writing: %w", f.Name, err)
		}
	}
	// WriteFile only applies the mode when creating, so always chmod
	if err := os.Chmod(f.Name, mode); err != nil {
		return Result{}, fmt.Errorf("file %s: chmod: %w", f.Name, err)
	}
	// TODO chown to f.User / f.Group
	return changed("file %s %s", f.Name, what), nil
}

// Exists checks if the file exists
func (f *FileTemplate) Exists() bool {
	if _, err := os.Stat(f.Name); err == nil {
		return true
	}
	return false
}

func (f *FileInsert) UnmarshalYAML(unmarshal func(interface{}) error) error {
	f.LineNum = -1

	type rawFileInsert FileInsert
	if err := unmarshal((*rawFileInsert)(f)); err != nil {
		log.Error().Err(err).Msg("failed to decode yaml")
		return err
	}
	log.Trace().Interface("f", f).Msg("what's in the box?!?!")
	return nil
}

func (f *FileInsert) Ensure(pretend bool) (Result, error) {
	if f.AfterLine == "" && f.LineNum == -1 {
		return Result{}, fmt.Errorf("file insert %s: no after_line or line_num specified", f.Name)
	}
	lines, mode, err := readLines(f.Name)
	if err != nil {
		return Result{}, fmt.Errorf("file insert %s: %w", f.Name, err)
	}
	newLines, didChange, err := insertLines(lines, f.Text, f.LineNum, f.AfterLine)
	if err != nil {
		return Result{}, fmt.Errorf("file insert %s: %w", f.Name, err)
	}
	if !didChange {
		return unchanged("file %s already contains the inserted text", f.Name), nil
	}
	if pretend {
		return changed("file %s would have text inserted", f.Name), nil
	}
	if err := writeLines(f.Name, newLines, mode); err != nil {
		return Result{}, fmt.Errorf("file insert %s: %w", f.Name, err)
	}
	return changed("file %s had text inserted", f.Name), nil
}

// insertLines inserts text before line lineNum (1-based; -1 to skip) and/or
// after every line equal to afterLine ("" to skip). It is a no-op when the
// text is already in place.
func insertLines(lines []string, text string, lineNum int64, afterLine string) ([]string, bool, error) {
	text = strings.TrimRight(text, "\r\n")
	didChange := false

	if lineNum != -1 {
		switch {
		case lineNum < 1 || lineNum > int64(len(lines))+1:
			return nil, false, fmt.Errorf("line_num %d is outside the file (%d lines)", lineNum, len(lines))
		case lineNum <= int64(len(lines)) && lines[lineNum-1] == text:
			// already done
		default:
			i := lineNum - 1
			lines = append(lines[:i:i], append([]string{text}, lines[i:]...)...)
			didChange = true
		}
	}

	if afterLine != "" && !slices.Contains(lines, text) {
		found := false
		out := make([]string, 0, len(lines)+1)
		for _, line := range lines {
			out = append(out, line)
			if line == afterLine {
				out = append(out, text)
				found = true
			}
		}
		if !found {
			return nil, false, fmt.Errorf("after_line %q not found", afterLine)
		}
		lines = out
		didChange = true
	}
	return lines, didChange, nil
}

func (f *FileChange) UnmarshalYAML(unmarshal func(interface{}) error) error {
	// we set the default to a random string that should never appear in a file
	f.Done = "8df59722fca35a8de040c0490e7add0cab6b0751a4c0dc15a066ae174b63f274"

	type rawFileChange FileChange
	if err := unmarshal((*rawFileChange)(f)); err != nil {
		log.Error().Err(err).Msg("failed to decode yaml")
		return err
	}
	log.Trace().Interface("f", f).Msg("what's in the box?!?!")
	return nil
}

// TODO handle \r's
func (f *FileChange) Ensure(pretend bool) (Result, error) {
	if f.Search == "" {
		return Result{}, fmt.Errorf("file change %s: search is not set", f.Name)
	}
	lines, mode, err := readLines(f.Name)
	if err != nil {
		return Result{}, fmt.Errorf("file change %s: %w", f.Name, err)
	}
	newLines, didChange, err := changeLines(lines, f.Search, f.Replace, f.Done)
	if err != nil {
		return Result{}, fmt.Errorf("file change %s: %w", f.Name, err)
	}
	if !didChange {
		return unchanged("file %s needs no change", f.Name), nil
	}
	if pretend {
		return changed("file %s would be changed", f.Name), nil
	}
	if err := writeLines(f.Name, newLines, mode); err != nil {
		return Result{}, fmt.Errorf("file change %s: %w", f.Name, err)
	}
	return changed("file %s changed", f.Name), nil
}

// changeLines applies a regex search/replace to every matching line. It is a
// no-op if any line already equals replace or contains done.
func changeLines(lines []string, search, replace, done string) ([]string, bool, error) {
	rgx, err := regexp.Compile(search)
	if err != nil {
		return nil, false, fmt.Errorf("invalid search regex: %w", err)
	}
	for _, line := range lines {
		if line == replace || (done != "" && strings.Contains(line, done)) {
			return lines, false, nil
		}
	}
	didChange := false
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = line
		if rgx.MatchString(line) {
			out[i] = rgx.ReplaceAllString(line, replace)
			didChange = didChange || out[i] != line
		}
	}
	return out, didChange, nil
}

// readLines returns a file's lines (without line endings) and its mode.
func readLines(name string) ([]string, fs.FileMode, error) {
	fi, err := os.Stat(name)
	if err != nil {
		return nil, 0, err
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, 0, err
	}
	text := strings.TrimRight(string(data), "\n")
	if text == "" {
		return nil, fi.Mode().Perm(), nil
	}
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], "\r")
	}
	return lines, fi.Mode().Perm(), nil
}

// writeLines writes lines back to a file with a trailing newline.
func writeLines(name string, lines []string, mode fs.FileMode) error {
	return os.WriteFile(name, []byte(strings.Join(lines, "\n")+"\n"), mode)
}

func (f *FileLink) UnmarshalYAML(unmarshal func(interface{}) error) error {
	f.Symbolic = true
	type rawFileLink FileLink
	if err := unmarshal((*rawFileLink)(f)); err != nil {
		log.Error().Err(err).Msg("failed to decode yaml")
		return err
	}
	return nil
}

func (f *FileLink) Ensure(pretend bool) (Result, error) {
	if !f.Symbolic {
		return Result{}, fmt.Errorf("file link %s: hard links are not implemented yet", f.Name)
	}
	linkInfo, err := os.Lstat(f.Name)
	switch {
	case err == nil && linkInfo.Mode()&os.ModeSymlink != 0:
		existingTarget, err := os.Readlink(f.Name)
		if err != nil {
			return Result{}, fmt.Errorf("file link %s: reading existing symlink: %w", f.Name, err)
		}
		if existingTarget == f.Target {
			return unchanged("symlink %s already points to %s", f.Name, f.Target), nil
		}
		log.Warn().Str("link", f.Name).Str("existing_target", existingTarget).Str("desired_target", f.Target).Msg("symlink exists with different target, skipping")
		return unchanged("symlink %s points to %s, not %s (not corrected)", f.Name, existingTarget, f.Target), nil
	case err == nil:
		log.Warn().Str("link", f.Name).Msg("destination exists but is not a symlink, skipping")
		return unchanged("%s exists and is not a symlink (not corrected)", f.Name), nil
	case !os.IsNotExist(err):
		return Result{}, fmt.Errorf("file link %s: %w", f.Name, err)
	}

	if pretend {
		return changed("symlink %s -> %s would be created", f.Name, f.Target), nil
	}
	if err := os.Symlink(f.Target, f.Name); err != nil {
		return Result{}, fmt.Errorf("file link %s: %w", f.Name, err)
	}
	return changed("symlink %s -> %s created", f.Name, f.Target), nil
}
