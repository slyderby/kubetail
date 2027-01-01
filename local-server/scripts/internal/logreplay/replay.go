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
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs/logline"
)

// containerLog is one container's log, its entries of a warning or worse, and its
// suspects, alone.
type containerLog struct {
	first, last time.Time
	lines       int
	bytes       int
	levels      [logdetect.LevelError + 1]int // entries by level
	suspects    int                           // entries that name no level and read like an error
	entries     []logdetect.Entry
}

func (l *containerLog) count(level logdetect.Level) int { return l.levels[level] }

func (l *containerLog) total() int {
	n := 0
	for _, c := range l.levels {
		n += c
	}
	return n
}

func (l *containerLog) add(e logdetect.Entry) {
	l.levels[e.Level]++
	suspect := e.Suspect()
	if suspect {
		l.suspects++
	}
	if suspect || e.Level >= logdetect.LevelWarn {
		l.entries = append(l.entries, e)
	}
}

// readLog reads what `kubectl logs --timestamps` wrote. A line with no timestamp is
// kubectl's own and is left out.
func readLog(r io.Reader) *containerLog {
	l := &containerLog{}
	var a logdetect.Assembler
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadString('\n')
		l.bytes += len(line)
		stamp, message, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		if at, bad := time.Parse(time.RFC3339Nano, stamp); bad == nil {
			if l.first.IsZero() {
				l.first = at
			}
			l.last = at
			l.lines++
			if e, ok := a.Add(at, logline.StripControl(message)); ok {
				l.add(e)
			}
		}
		if err != nil {
			break
		}
	}
	if e, ok := a.Flush(); ok {
		l.add(e)
	}
	return l
}

const (
	// lateStart is how long after its start a container's first line may come and
	// still be its first: later, the log was rotated and its beginning is gone.
	lateStart = 5 * time.Minute
	// fewLines is a log too short to have been rotated.
	fewLines = 1000
)

// Replayed is one service's logs, ready for the detector.
type Replayed struct {
	Service    Service
	Start, End time.Time // the stretch every container's log covers whole
	Lines      int
	Bytes      int
	Errors     int
	Warnings   int
	NoLevel    int // entries that name no level
	Suspects   int // of those, the ones that read like an error
	Entries    int
	loud       []logdetect.Entry // warnings, errors and suspects, in order of time
}

// ReadSaved is what the fetch into dir picked.
func ReadSaved(dir string) (Saved, error) {
	var saved Saved
	b, err := os.ReadFile(filepath.Join(dir, "services.json"))
	if err != nil {
		return saved, err
	}
	if err := json.Unmarshal(b, &saved); err != nil {
		return saved, fmt.Errorf("read services.json: %w", err)
	}
	return saved, nil
}

// Load reads the folder a fetch left.
func Load(dir string) ([]Replayed, error) {
	saved, err := ReadSaved(dir)
	if err != nil {
		return nil, err
	}
	var out []Replayed
	for _, s := range saved.Services {
		r, err := load(dir, s, saved.FetchedAt)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// load reads the logs of one service. With no line at all, its stretch is empty.
func load(dir string, s Service, end time.Time) (Replayed, error) {
	r := Replayed{Service: s, Start: end, End: end}
	var whole time.Time
	for _, c := range s.Containers {
		f, err := os.Open(filepath.Join(dir, c.File))
		if err != nil {
			return r, err
		}
		l := readLog(f)
		_ = f.Close()
		if l.lines == 0 {
			continue
		}
		if l.first.Before(r.Start) {
			r.Start = l.first
		}
		if l.lines > fewLines && l.first.Sub(c.StartedAt) > lateStart && l.first.After(whole) {
			whole = l.first
		}
		r.Lines += l.lines
		r.Bytes += l.bytes
		r.Errors += l.count(logdetect.LevelError)
		r.Warnings += l.count(logdetect.LevelWarn)
		r.NoLevel += l.count(logdetect.LevelNone)
		r.Suspects += l.suspects
		r.Entries += l.total()
		r.loud = append(r.loud, l.entries...)
	}
	if whole.After(r.Start) {
		r.Start = whole
	}
	slices.SortStableFunc(r.loud, func(a, b logdetect.Entry) int { return a.Time.Compare(b.Time) })
	return r, nil
}

// Learn is how much of r the detector learns from: half, and no more than most.
func (r Replayed) Learn(most time.Duration) time.Duration { return min(most, r.End.Sub(r.Start)/2) }

// Watched is the rest, where findings are made.
func (r Replayed) Watched(most time.Duration) time.Duration {
	return r.End.Sub(r.Start) - r.Learn(most)
}

// Detect runs the detector over r. cfg.Learn is the most it learns from.
func (r Replayed) Detect(cfg logdetect.Config) *logdetect.Detector {
	cfg.Learn = r.Learn(cfg.Learn)
	d := logdetect.New(cfg, r.Start)
	for _, e := range r.loud {
		d.Observe(e)
	}
	return d
}

// Variant is a setting to compare.
type Variant struct {
	Name   string
	Config logdetect.Config
}

// Variants is the default setting, then one change to it at a time, then the
// quietest changes together.
func Variants() []Variant {
	change := func(name string, set func(*logdetect.Config)) Variant {
		c := logdetect.DefaultConfig
		set(&c)
		return Variant{Name: name, Config: c}
	}
	return []Variant{
		change("default", func(*logdetect.Config) {}),
		change("levels alone", func(c *logdetect.Config) { c.Suspects = false }),
		change("new errors only", func(c *logdetect.Config) { c.NewWarnings = false }),
		change("new after 10", func(c *logdetect.Config) { c.NewCount = 10 }),
		change("new after 20", func(c *logdetect.Config) { c.NewCount = 20 }),
		change("burst x5", func(c *logdetect.Config) { c.SpikeFactor = 5 }),
		change("strict", func(c *logdetect.Config) { c.NewWarnings, c.NewCount, c.SpikeFactor = false, 10, 5 }),
	}
}

// Print writes the replay in numbers. A service is its number in the report.
func Print(w io.Writer, services []Replayed) {
	most := logdetect.DefaultConfig.Learn
	fmt.Fprintln(w, "service  pods  hours  watched      lines    MiB  errors  warnings  no level  suspects  patterns")
	for i, r := range services {
		fmt.Fprintf(w, "%7d %5d %6.1f %8.1f %10d %6.1f %7d %9d %8.0f%% %9d %9d\n", i+1, r.Service.pods(), r.End.Sub(r.Start).Hours(), r.Watched(most).Hours(),
			r.Lines, float64(r.Bytes)/(1<<20), r.Errors, r.Warnings, 100*float64(r.NoLevel)/float64(max(1, r.Entries)), r.Suspects, len(r.Detect(logdetect.DefaultConfig).Norm()))
	}
	fmt.Fprintln(w, "\nfindings by service (new patterns, bursts), and a day over all of them")
	for _, v := range Variants() {
		fmt.Fprintf(w, "%-16s", v.Name)
		perDay := 0.0
		for _, r := range services {
			fresh, bursts := 0, 0
			found := r.Detect(v.Config).Findings()
			for _, f := range found {
				if len(f.New) > 0 {
					fresh++
				}
				if f.Spike {
					bursts++
				}
			}
			if len(found) > 0 {
				perDay += float64(len(found)) / r.Watched(v.Config.Learn).Hours() * 24
			}
			fmt.Fprintf(w, "  %3d (%d, %d)", len(found), fresh, bursts)
		}
		fmt.Fprintf(w, "  %6.1f a day\n", perDay)
	}
}
