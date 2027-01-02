// Copyright 2024 The Kubetail Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package logreplay

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Stream runs kubectl with args and writes its output to w as it comes.
type Stream func(ctx context.Context, w io.Writer, args ...string) error

// NewStream is NewKubectl for a command that runs until it is stopped.
func NewStream(kubeContext string) Stream {
	return func(ctx context.Context, w io.Writer, args ...string) error {
		cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--context", kubeContext}, args...)...)
		cmd.Stdout = w
		cmd.WaitDelay = 5 * time.Second // a credential helper may hold the output open
		return cmd.Run()
	}
}

// CollectOptions is what a collection follows.
type CollectOptions struct {
	Dir      string
	Services []Service // the workloads to follow, as an earlier fetch saved them
	// Every is how often new pods are looked for, and how long a dropped stream
	// waits before it is opened again.
	Every time.Duration
}

// Collected is a collection in numbers.
type Collected struct {
	Containers int
	Bytes      int64
	Dropped    int           // streams that ended and were opened again
	Unlisted   int           // looks for new pods that failed
	Silence    time.Duration // the longest stretch in which no container wrote a line
}

// Collect follows the logs of the workloads until ctx ends and leaves them in o.Dir
// as Fetch does. It outlives a lost connection: what the cluster still holds of the
// gap is read when it is back.
func Collect(ctx context.Context, kubectl Kubectl, stream Stream, o CollectOptions, now func() time.Time) (Collected, error) {
	c := &collection{o: o, stream: stream, now: now, files: map[string]*followed{}, lastLine: now()}
	if err := os.MkdirAll(filepath.Join(o.Dir, "logs"), 0o700); err != nil {
		return c.n, err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	tick := time.NewTicker(o.Every)
	defer tick.Stop()
	var wg sync.WaitGroup
	err := c.look(ctx, kubectl, &wg)
	for err == nil && ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-tick.C:
			err = c.look(ctx, kubectl, &wg)
		}
	}
	stop()
	wg.Wait()
	c.n.Containers = len(c.files)
	c.n.Silence = max(c.n.Silence, now().Sub(c.lastLine))
	return c.n, errors.Join(err, c.save())
}

type collection struct {
	o      CollectOptions
	stream Stream
	now    func() time.Time

	files map[string]*followed // by service, pod and container: a restart goes on in one file

	mu       sync.Mutex // guards what the followers count
	n        Collected
	lastLine time.Time
}

// followed is one container's log: the file it is written to and the newest line in it.
type followed struct {
	c         *collection
	service   int
	container Container
	file      *os.File
	rest      []byte // a line whose end has not come
	last      time.Time
}

// look starts following the containers that are new and saves the list of all. Only a
// file that cannot be made ends the collection.
func (c *collection) look(ctx context.Context, kubectl Kubectl, wg *sync.WaitGroup) error {
	var only []string
	for _, s := range c.o.Services {
		only = append(only, s.Namespace+"/"+s.Name)
	}
	list, err := kubectl(ctx, "get", "pods", "--all-namespaces", "--field-selector=status.phase=Running", "-o", "json")
	var found []Service
	if err == nil {
		found, err = workloads(list, nil, only)
	}
	if err != nil {
		if ctx.Err() == nil {
			c.mu.Lock()
			c.n.Unlisted++
			c.mu.Unlock()
		}
		return nil
	}
	for i, want := range c.o.Services {
		for _, s := range found {
			if !s.same(want) {
				continue
			}
			for _, ct := range s.Containers {
				key := fmt.Sprint(i, "/", ct.Pod, "/", ct.Name)
				if c.files[key] != nil {
					continue
				}
				f, err := c.open(i, ct)
				if err != nil {
					return err
				}
				c.files[key] = f
				wg.Go(func() { f.follow(ctx, want.Namespace) })
			}
		}
	}
	return c.save()
}

func (c *collection) open(service int, ct Container) (*followed, error) {
	ct.File = filepath.Join("logs", strconv.Itoa(len(c.files)+1)+".log")
	file, err := os.OpenFile(filepath.Join(c.o.Dir, ct.File), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	return &followed{c: c, service: service, container: ct, file: file}, err
}

// save writes the list of what was followed so far, so that a collection cut short
// can be replayed.
func (c *collection) save() error {
	saved := Saved{FetchedAt: c.now().UTC(), Services: slices.Clone(c.o.Services)}
	for i := range saved.Services {
		saved.Services[i].Containers = nil
	}
	for _, f := range c.files {
		s := &saved.Services[f.service]
		s.Containers = append(s.Containers, f.container)
	}
	for _, s := range saved.Services {
		slices.SortFunc(s.Containers, func(a, b Container) int {
			return cmp.Or(a.StartedAt.Compare(b.StartedAt), cmp.Compare(a.File, b.File))
		})
	}
	b, _ := json.MarshalIndent(saved, "", "  ") // strings and times always marshal
	return os.WriteFile(filepath.Join(c.o.Dir, "services.json"), b, 0o600)
}

// follow writes the container's log until ctx ends, and opens a stream that ended
// again: the container may be back after a restart, or the connection. One that is
// gone for good costs a refused request each time.
func (f *followed) follow(ctx context.Context, namespace string) {
	defer f.file.Close()
	for {
		args := []string{"logs", "-n", namespace, f.container.Pod, "-c", f.container.Name, "--timestamps", "--follow"}
		if !f.last.IsZero() {
			args = append(args, "--since-time="+f.last.UTC().Format(time.RFC3339))
		}
		before := f.last
		_ = f.c.stream(ctx, f, args...)
		f.rest = nil
		select {
		case <-ctx.Done():
			return
		case <-time.After(f.c.o.Every):
		}
		if f.last.After(before) {
			f.c.mu.Lock()
			f.c.n.Dropped++
			f.c.mu.Unlock()
		}
	}
}

// Write keeps the whole lines of p newer than the newest one written: --since-time
// counts in seconds, so a stream opened again repeats some.
func (f *followed) Write(p []byte) (int, error) {
	f.rest = append(f.rest, p...)
	for {
		i := bytes.IndexByte(f.rest, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := f.rest[:i+1]
		f.rest = f.rest[i+1:]
		stamp, _, _ := bytes.Cut(line, []byte(" "))
		at, err := time.Parse(time.RFC3339Nano, string(stamp))
		if err != nil || !at.After(f.last) {
			continue
		}
		if _, err := f.file.Write(line); err != nil {
			return 0, err
		}
		f.last = at
		f.c.wrote(len(line), at)
	}
}

func (c *collection) wrote(n int, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n.Bytes += int64(n)
	if at.After(c.lastLine) {
		c.n.Silence = max(c.n.Silence, at.Sub(c.lastLine))
		c.lastLine = at
	}
}
