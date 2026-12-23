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

// TODO handle stopped desired state

package laws

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"

	"github.com/iggy/govern/pkg/facts"
	"github.com/rs/zerolog/log"
)

// Service - package info
type Service struct {
	// Name       string
	State      string `yaml:",omitempty"`
	Persistent bool   `yaml:",omitempty"`
	RunLevel   string `yaml:",omitempty"`

	// CommonFields
	Name   string
	Before []string
	After  []string
}

func (s *Service) UnmarshalYAML(unmarshal func(interface{}) error) error {
	s.State = "started"
	s.Persistent = true
	s.RunLevel = "default"

	type raw Service
	if err := unmarshal((*raw)(s)); err != nil {
		log.Error().Err(err).Msg("failed to decode yaml")
		return err
	}
	return nil
}

// UnmarshalYAML - This fills in default values if they aren't specified
// func (s *Service) UnmarshalYAML(value *yaml.Node) error {
// 	// defaults
// 	s.State = "enabled"
// 	s.Persistent = true
// 	s.RunLevel = "default"

// 	log.Trace().Interface("Node", value).Msg("UnmarshalYAML Service")
// 	if value.Tag != "!!map" {
// 		return fmt.Errorf("unable to unmarshal yaml: value not map (%s)", value.Tag)
// 	}
// 	for i, node := range value.Content {
// 		log.Trace().Interface("node1", node).Msg("user unmarshal")
// 		switch node.Value {
// 		case "state":
// 			s.State = value.Content[i+1].Value
// 		case "persistent":
// 			s.Persistent, _ = strconv.ParseBool(value.Content[i+1].Value)
// 		case "run_level":
// 			s.RunLevel = value.Content[i+1].Value
// 		}
// 	}
// 	log.Trace().Interface("service", s).Msg("UnmarshalYAML service")

// 	return nil
// }

// CurrentState - get current state of service ("started" or "stopped")
func (s *Service) CurrentState() (string, error) {
	log.Debug().Str("distro family", facts.Facts.Distro.Family).Str("service", s.Name).Msg("checking service state")
	switch facts.Facts.Distro.Family {
	case "alpine":
		cmd := exec.Command("rc-service", s.Name, "status")
		var out bytes.Buffer
		cmd.Stdout = &out
		// a non-zero exit is expected for stopped services; the exit code is
		// what we care about
		_ = cmd.Run()
		if cmd.ProcessState == nil {
			return "", fmt.Errorf("rc-service could not be run")
		}
		switch cmd.ProcessState.ExitCode() {
		case 0:
			return "started", nil
		case 3:
			return "stopped", nil
		default:
			return "", fmt.Errorf("rc-service %s status exited %d: %s", s.Name, cmd.ProcessState.ExitCode(), strings.TrimSpace(out.String()))
		}
	default:
		return "", fmt.Errorf("don't know how to handle services on distro family %q", facts.Facts.Distro.Family)
	}
}

// enabledInRunlevel reports whether an OpenRC service is in the configured runlevel.
func (s *Service) enabledInRunlevel() (bool, error) {
	out, err := exec.Command("rc-update", "show", s.RunLevel).Output()
	if err != nil {
		return false, fmt.Errorf("rc-update show %s: %w", s.RunLevel, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if name, _, ok := strings.Cut(line, "|"); ok && strings.TrimSpace(name) == s.Name {
			return true, nil
		}
	}
	return false, nil
}

// FIXME changing the runlevel doesn't update the service
// Ensure - ensure service is in desired state
func (s *Service) Ensure(pretend bool) (Result, error) {
	log.Debug().Str("service name", s.Name).Msg("Service ensure")
	if s.State != "started" {
		return Result{}, fmt.Errorf("service %s: state %q is not implemented yet (only \"started\")", s.Name, s.State)
	}
	cstate, err := s.CurrentState()
	if err != nil {
		return Result{}, fmt.Errorf("service %s: %w", s.Name, err)
	}
	needStart := cstate != s.State
	needEnable := false
	if s.Persistent {
		enabled, err := s.enabledInRunlevel()
		if err != nil {
			return Result{}, fmt.Errorf("service %s: %w", s.Name, err)
		}
		needEnable = !enabled
	}

	var actions []string
	if needStart {
		actions = append(actions, "start")
	}
	if needEnable {
		actions = append(actions, "add to runlevel "+s.RunLevel)
	}
	if len(actions) == 0 {
		return unchanged("service %s in desired state", s.Name), nil
	}
	if pretend {
		return changed("service %s would: %s", s.Name, strings.Join(actions, ", ")), nil
	}

	// only alpine/OpenRC gets this far (CurrentState rejects other distros)
	if needStart {
		if out, err := exec.Command("rc-service", s.Name, "start").CombinedOutput(); err != nil {
			return Result{}, fmt.Errorf("service %s: rc-service start: %w: %s", s.Name, err, strings.TrimSpace(string(out)))
		}
	}
	if needEnable {
		if out, err := exec.Command("rc-update", "add", s.Name, s.RunLevel).CombinedOutput(); err != nil {
			return Result{}, fmt.Errorf("service %s: rc-update add: %w: %s", s.Name, err, strings.TrimSpace(string(out)))
		}
	}
	return changed("service %s: %s", s.Name, strings.Join(actions, ", ")), nil
}
