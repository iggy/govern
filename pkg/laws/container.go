// Copyright © 2023 Iggy <iggy@theiggy.com>
//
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
package laws

import (
	"fmt"
	"strings"

	docker "github.com/fsouza/go-dockerclient"

	"github.com/rs/zerolog/log"
)

// HealthCheckOpts - This is a struct for the healthcheck options
type HealthCheckOpts struct {
	Enabled     bool
	Command     string
	Interval    string
	Retries     int
	StartPeriod string
	Timeout     string
}

// LogOpts - This is a struct for the log options
type LogOpts struct {
	Driver string // none|json-file|syslog|journald|gelf|fluentd|awslogs|splunk
	Opt    map[string]string
}

// Container -  This is a struct for the container
type Container struct {
	// Name          string
	Image         string
	Running       bool
	Volumes       map[string]string
	Environment   map[string]string
	Labels        map[string]string
	LogDriver     string
	Hostname      string
	Network       string // bridge|none|container:<name|id>|host|<network-name|network-id>
	HealthCheck   HealthCheckOpts
	Privileged    bool
	PublishAll    bool
	Publish       map[string]string
	RestartPolicy string // no|on-failure[:max-retries]|always|unless-stopped

	// CommonFields
	Name   string
	Before []string
	After  []string
}

// UnmarshalYAML - This fills in default values if they aren't specified
func (c *Container) UnmarshalYAML(unmarshal func(interface{}) error) error {
	// set default values
	c.Running = true
	c.Labels = map[string]string{"StartedBy": "Govern"}
	c.Privileged = false

	type rawContainer Container
	if err := unmarshal((*rawContainer)(c)); err != nil {
		log.Error().Err(err).Msg("failed to decode yaml")
		return err
	}

	return nil
}

// IsRunning -  This checks if the container is running
func (c *Container) IsRunning() (bool, error) {
	client, err := docker.NewClientFromEnv()
	if err != nil {
		return false, fmt.Errorf("creating docker client: %w", err)
	}
	return c.isRunning(client)
}

func (c *Container) isRunning(client *docker.Client) (bool, error) {
	log.Trace().Interface("c", c).Msg("Container.Running()")
	l, err := client.ListContainers(docker.ListContainersOptions{
		Filters: map[string][]string{
			"name":   {c.Name},
			"status": {"running"},
		},
	})
	if err != nil {
		return false, fmt.Errorf("listing containers: %w", err)
	}
	for _, cList := range l {
		if len(cList.Names) > 0 && c.Name == strings.TrimLeft(cList.Names[0], "/") {
			log.Debug().Msgf("Container running: %s", c.Name)
			return true, nil
		}
	}
	return false, nil
}

// Ensure - run the container if it isn't running
func (c *Container) Ensure(pretend bool) (Result, error) {
	if !c.Running {
		// TODO stop/remove containers that shouldn't be running
		return Result{}, fmt.Errorf("container %s: running: false is not implemented yet", c.Name)
	}
	client, err := docker.NewClientFromEnv()
	if err != nil {
		return Result{}, fmt.Errorf("container %s: creating docker client: %w", c.Name, err)
	}
	running, err := c.isRunning(client)
	if err != nil {
		return Result{}, fmt.Errorf("container %s: %w", c.Name, err)
	}
	if running {
		return unchanged("container %s running", c.Name), nil
	}
	if pretend {
		return changed("container %s would be started", c.Name), nil
	}

	if !isImagePulled(*client, c.Image) {
		log.Info().Str("image", c.Image).Msg("image doesn't exist, pulling")
		repo, tag, _ := strings.Cut(c.Image, ":")
		if tag == "" {
			tag = "latest"
		}
		if err := client.PullImage(docker.PullImageOptions{Repository: repo, Tag: tag}, docker.AuthConfiguration{}); err != nil {
			return Result{}, fmt.Errorf("container %s: pulling image %s: %w", c.Name, c.Image, err)
		}
	}

	if !isContainerCreated(*client, c.Name) {
		log.Trace().Msg("container doesn't exist, creating")
		_, err := client.CreateContainer(docker.CreateContainerOptions{
			Name: c.Name,
			Config: &docker.Config{
				Labels: c.Labels,
				Image:  c.Image,
				// Volumes: c.Volumes,
				// Healthcheck: c.HealthCheck,
			},
		})
		if err != nil {
			return Result{}, fmt.Errorf("container %s: creating: %w", c.Name, err)
		}
	}
	// docker accepts a container name anywhere it accepts an ID
	if err := client.StartContainer(c.Name, &docker.HostConfig{}); err != nil {
		return Result{}, fmt.Errorf("container %s: starting: %w", c.Name, err)
	}
	return changed("container %s started", c.Name), nil
}

func isImagePulled(dc docker.Client, name string) bool {
	listImagesOpts := docker.ListImagesOptions{
		Filter: name,
	}
	imgs, err := dc.ListImages(listImagesOpts)
	if err != nil {
		log.Error().Err(err).Msg("")
	}
	for _, i := range imgs {
		log.Trace().Str("i.ID", i.ID).Str("i.ParentID", i.ParentID).Interface("i", i).Msg("img")
		// >1 is something I've never seen, <1 means the image isn't tagged
		if len(i.RepoTags) != 1 {
			if len(i.RepoTags) > 1 {
				log.Warn().Strs("RepoTags", i.RepoTags).Msg("unexpected RepoTags length")
			}
			return false
		}
		if i.RepoTags[0] == name {
			return true
		}
	}
	return false
}

func isContainerCreated(dc docker.Client, name string) bool {
	listContainersOpts := docker.ListContainersOptions{
		Filters: map[string][]string{
			// 	"name": {name},
			"status": {"created", "restarting", "paused", "exited", "dead"},
		},
	}
	l, err := dc.ListContainers(listContainersOpts)
	if err != nil {
		log.Warn().Err(err).Msg("failed to get container list")
	}
	log.Trace().Interface("container list", l).Msg("")
	for _, cList := range l {
		log.Trace().
			Interface("container", cList).
			Str("name", strings.TrimLeft(cList.Names[0], "/")).
			Str("yaml name", name).
			Msg("isContainerCreated")
		if name == strings.TrimLeft(cList.Names[0], "/") {
			log.Debug().Msgf("Container exists: %s", name)
			return true
		}
	}

	return false
}
