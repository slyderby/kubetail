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

// Package logreplay runs the log detector over logs a cluster still holds, to
// show how many findings it would have made. It reads with kubectl, keeps what it
// reads in one private folder, and prints numbers alone: every name and line stays
// in that folder.
package logreplay

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
)

const (
	// sampleLines is how much of a workload's log tells how many errors it writes.
	sampleLines = 2000
	// rotatesAt is the size the kubelet rotates a log at, by default. A log is
	// served from its latest file alone.
	rotatesAt = 10 << 20
	// maxFetch bounds one container's log.
	maxFetch = 2 * rotatesAt
	// maxPods is the most pods of a workload that are read, the oldest first.
	maxPods = 10
	// parallel is how many logs are read at once.
	parallel = 4
)

// Kubectl runs kubectl with args and answers its output.
type Kubectl func(ctx context.Context, args ...string) ([]byte, error)

// NewKubectl runs the kubectl on PATH against one context, which it names on each
// call: it never changes the kubeconfig's current one.
func NewKubectl(kubeContext string) Kubectl {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--context", kubeContext, "--request-timeout=2m"}, args...)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return out, fmt.Errorf("kubectl %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
}

// Service is a workload whose logs are replayed.
type Service struct {
	Namespace  string      `json:"namespace"`
	Kind       string      `json:"kind"`
	Name       string      `json:"name"`
	Containers []Container `json:"containers"`
}

// Container is one running container and the file its log is saved in.
type Container struct {
	Pod       string    `json:"pod"`
	Name      string    `json:"name"`
	StartedAt time.Time `json:"startedAt"`
	File      string    `json:"file,omitempty"`
}

// Saved is what a fetch leaves in its folder, as services.json.
type Saved struct {
	FetchedAt time.Time `json:"fetchedAt"`
	Services  []Service `json:"services"`
}

// FetchOptions is what a fetch reads.
type FetchOptions struct {
	Dir            string
	Services       int           // how many workloads to keep
	SkipNamespaces []string      // read no workload of these
	Only           []string      // namespace/name of the workloads to read; empty picks the ones with the most errors
	Except         []Service     // workloads to leave out, as an earlier fetch saved them
	MinSpan        time.Duration // a workload whose log holds less is passed over
}

// Fetched is a fetch in numbers.
type Fetched struct {
	Workloads int // running, outside the skipped namespaces and workloads
	WithError int // whose sample holds an error or a suspect
	TooShort  int // passed over for MinSpan
	Failed    int // logs that could not be read; errors.txt says why
	// Over the samples of every workload, chosen or not: their entries, those that
	// name no level, and those of them that read like an error. A workload of
	// Silent writes such errors alone.
	Sampled, NoLevel, Suspects, Silent int
}

type candidate struct {
	service  Service
	perHour  float64 // errors and suspects, by the sample
	lasts    time.Duration
	readable bool

	sampled, noLevel, errors, suspects int
}

// Fetch picks the workloads and saves their logs under o.Dir.
func Fetch(ctx context.Context, kubectl Kubectl, o FetchOptions, now func() time.Time) (Saved, Fetched, error) {
	var n Fetched
	out, err := kubectl(ctx, "get", "pods", "--all-namespaces", "--field-selector=status.phase=Running", "-o", "json")
	if err != nil {
		return Saved{}, n, err
	}
	services, err := workloads(out, o.SkipNamespaces, o.Only)
	if err != nil {
		return Saved{}, n, err
	}
	services = slices.DeleteFunc(services, func(s Service) bool {
		return slices.ContainsFunc(o.Except, s.same)
	})
	n.Workloads = len(services)
	var failures failures
	saved := Saved{FetchedAt: now().UTC()}

	candidates := make([]candidate, len(services))
	each(len(services), func(i int) { candidates[i] = sample(ctx, kubectl, services[i], saved.FetchedAt, &failures) })
	for _, c := range candidates {
		n.Sampled += c.sampled
		n.NoLevel += c.noLevel
		n.Suspects += c.suspects
		if c.errors == 0 && c.suspects > 0 {
			n.Silent++
		}
	}
	candidates = slices.DeleteFunc(candidates, func(c candidate) bool { return !c.readable || c.perHour == 0 && len(o.Only) == 0 })
	n.WithError = len(candidates)
	slices.SortStableFunc(candidates, func(a, b candidate) int { return cmp.Compare(b.perHour, a.perHour) })

	for _, c := range candidates {
		if len(saved.Services) == o.Services {
			break
		}
		if c.lasts < o.MinSpan && len(o.Only) == 0 {
			n.TooShort++
			continue
		}
		s, err := save(ctx, kubectl, o.Dir, len(saved.Services)+1, c.service, &failures)
		if err != nil {
			return saved, n, err
		}
		if len(s.Containers) == 0 {
			continue
		}
		r, err := load(o.Dir, s, saved.FetchedAt)
		if err != nil {
			return saved, n, err
		}
		// The sample guessed how long the log lasts; this is how long it does.
		if r.End.Sub(r.Start) < o.MinSpan && len(o.Only) == 0 {
			n.TooShort++
			continue
		}
		saved.Services = append(saved.Services, s)
	}
	n.Failed = len(failures.all)
	b, _ := json.MarshalIndent(saved, "", "  ") // strings and times always marshal
	return saved, n, errors.Join(ctx.Err(),
		os.WriteFile(filepath.Join(o.Dir, "services.json"), b, 0o600),
		os.WriteFile(filepath.Join(o.Dir, "errors.txt"), []byte(strings.Join(failures.all, "\n")), 0o600))
}

// failures collects why logs could not be read, for the folder alone.
type failures struct {
	mu  sync.Mutex
	all []string
}

func (f *failures) add(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.all = append(f.all, err.Error())
}

// each runs do for 0..n-1, a few at a time.
func each(n int, do func(i int)) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, parallel)
	for i := range n {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			do(i)
		})
	}
	wg.Wait()
}

type podList struct {
	Items []struct {
		Metadata struct {
			Namespace string            `json:"namespace"`
			Name      string            `json:"name"`
			Labels    map[string]string `json:"labels"`
			Owners    []struct {
				Kind       string `json:"kind"`
				Name       string `json:"name"`
				Controller bool   `json:"controller"`
			} `json:"ownerReferences"`
		} `json:"metadata"`
		Status struct {
			Containers []struct {
				Name  string `json:"name"`
				State struct {
					Running *struct {
						StartedAt time.Time `json:"startedAt"`
					} `json:"running"`
				} `json:"state"`
			} `json:"containerStatuses"`
		} `json:"status"`
	} `json:"items"`
}

// workloads groups the running pods of a pod list by the workload that owns them,
// each workload's containers oldest first. A Job's pods, and those nothing owns,
// are left out.
func workloads(list []byte, skip, only []string) ([]Service, error) {
	var pods podList
	if err := json.Unmarshal(list, &pods); err != nil {
		return nil, fmt.Errorf("read the pod list: %w", err)
	}
	byKey := map[string]*Service{}
	for _, p := range pods.Items {
		m := p.Metadata
		if slices.Contains(skip, m.Namespace) && len(only) == 0 {
			continue
		}
		for _, o := range m.Owners {
			kind, name := o.Kind, o.Name
			switch {
			case !o.Controller:
				continue
			case kind == "ReplicaSet":
				if hash := m.Labels["pod-template-hash"]; hash != "" {
					kind, name = "Deployment", strings.TrimSuffix(name, "-"+hash)
				}
			case kind != "StatefulSet" && kind != "DaemonSet":
				continue
			}
			if len(only) > 0 && !slices.Contains(only, m.Namespace+"/"+name) {
				continue
			}
			key := m.Namespace + "/" + kind + "/" + name
			if byKey[key] == nil {
				byKey[key] = &Service{Namespace: m.Namespace, Kind: kind, Name: name}
			}
			for _, c := range p.Status.Containers {
				if c.State.Running != nil {
					byKey[key].Containers = append(byKey[key].Containers, Container{Pod: m.Name, Name: c.Name, StartedAt: c.State.Running.StartedAt})
				}
			}
		}
	}
	out := make([]Service, 0, len(byKey))
	for _, s := range byKey {
		if len(s.Containers) == 0 {
			continue
		}
		slices.SortFunc(s.Containers, func(a, b Container) int {
			return cmp.Or(a.StartedAt.Compare(b.StartedAt), cmp.Compare(a.Pod, b.Pod), cmp.Compare(a.Name, b.Name))
		})
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b Service) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Kind, b.Kind))
	})
	return out, nil
}

// same is whether s and o are one workload.
func (s Service) same(o Service) bool {
	return s.Namespace == o.Namespace && s.Kind == o.Kind && s.Name == o.Name
}

// pods is how many pods s runs.
func (s Service) pods() int {
	names := map[string]bool{}
	for _, c := range s.Containers {
		names[c.Pod] = true
	}
	return len(names)
}

// sample reads the newest lines of the workload's oldest pod, to estimate how many
// errors an hour the workload writes and how long its log lasts.
func sample(ctx context.Context, kubectl Kubectl, s Service, now time.Time, failed *failures) candidate {
	c := candidate{service: s, lasts: now.Sub(s.Containers[0].StartedAt)}
	for _, ct := range s.Containers {
		if ct.Pod != s.Containers[0].Pod {
			continue
		}
		out, err := kubectl(ctx, "logs", "-n", s.Namespace, ct.Pod, "-c", ct.Name, "--timestamps", "--tail="+strconv.Itoa(sampleLines))
		if err != nil {
			failed.add(err)
			continue
		}
		c.readable = true
		log := readLog(bytes.NewReader(out))
		c.sampled += log.total()
		c.noLevel += log.count(logdetect.LevelNone)
		c.errors += log.count(logdetect.LevelError)
		c.suspects += log.suspects
		if log.lines == 0 {
			continue
		}
		// Up to now, not to the last line: a container may write at its start alone.
		span := now.Sub(log.first)
		c.perHour += float64(log.count(logdetect.LevelError)+log.suspects) / span.Hours() * float64(s.pods())
		if log.lines < sampleLines {
			continue // the sample is the whole log, back to the container's start
		}
		c.lasts = time.Duration(min(float64(c.lasts), float64(span)*rotatesAt/float64(len(out))))
	}
	return c
}

// save writes the logs of s under dir and answers s with the files it wrote.
func save(ctx context.Context, kubectl Kubectl, dir string, index int, s Service, failed *failures) (Service, error) {
	folder := filepath.Join("logs", strconv.Itoa(index))
	// What a workload passed over left there goes first.
	if err := errors.Join(os.RemoveAll(filepath.Join(dir, folder)), os.MkdirAll(filepath.Join(dir, folder), 0o700)); err != nil {
		return s, err
	}
	var kept []string
	containers := slices.DeleteFunc(slices.Clone(s.Containers), func(c Container) bool {
		if !slices.Contains(kept, c.Pod) && len(kept) < maxPods {
			kept = append(kept, c.Pod)
		}
		return !slices.Contains(kept, c.Pod)
	})
	errs := make([]error, len(containers))
	each(len(containers), func(i int) {
		c := &containers[i]
		out, err := kubectl(ctx, "logs", "-n", s.Namespace, c.Pod, "-c", c.Name, "--timestamps", "--limit-bytes="+strconv.Itoa(maxFetch))
		if err != nil {
			failed.add(err)
			return
		}
		file := filepath.Join(folder, strconv.Itoa(i+1)+".log")
		errs[i] = os.WriteFile(filepath.Join(dir, file), out, 0o600)
		c.File = file
	})
	s.Containers = slices.DeleteFunc(containers, func(c Container) bool { return c.File == "" })
	return s, errors.Join(errs...)
}
