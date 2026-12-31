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
	_ "embed"
	"html/template"
	"io"
	"time"

	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
)

//go:embed report.html
var reportHTML string

var reportTemplate = template.Must(template.New("report").Funcs(template.FuncMap{
	"local": func(t time.Time) string { return t.Local().Format("2 Jan 15:04") },
	"hours": func(d time.Duration) string { return d.Round(time.Minute).String() },
	"inc":   func(i int) int { return i + 1 },
	"isErr": func(l logdetect.Level) bool { return l == logdetect.LevelError },
}).Parse(reportHTML))

// The most a report lists of a service's norm and of a finding's patterns.
const (
	maxNorm     = 15
	maxPatterns = 8
)

type serviceReport struct {
	Replayed
	Learnt, WatchedFor time.Duration
	Findings           []*logdetect.Finding
	Norm               []*logdetect.Pattern
	MoreNorm           int
}

// Report writes the findings of the default setting as one page to judge them on:
// it loads nothing and sends nothing.
func Report(w io.Writer, services []Replayed) error {
	most := logdetect.DefaultConfig.Learn
	var data []serviceReport
	for _, r := range services {
		d := r.Detect(logdetect.DefaultConfig)
		norm := d.Norm()
		data = append(data, serviceReport{
			Replayed: r, Learnt: r.Learn(most), WatchedFor: r.Watched(most), Findings: d.Findings(),
			Norm: norm[:min(len(norm), maxNorm)], MoreNorm: max(0, len(norm)-maxNorm),
		})
	}
	return reportTemplate.Execute(w, struct {
		Services    []serviceReport
		MaxPatterns int
	}{data, maxPatterns})
}
