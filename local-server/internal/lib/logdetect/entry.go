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

package logdetect

import (
	"regexp"
	"strings"
	"time"
)

// maxRaw is the most of an entry's text kept, in bytes: a stack trace's head.
const maxRaw = 4 << 10

// Entry is one log entry: a line, and the lines of the stack trace beneath it.
type Entry struct {
	Time  time.Time
	Level Level
	Text  string // what its pattern is made of
	Raw   string // the entry as written, cut at maxRaw
	line  string // its first line, whole
}

var (
	// traceLine is a line that only a stack trace writes, besides an indented one.
	traceLine = regexp.MustCompile(`^(?:Caused by: |\.\.\. \d+ (?:more|common frames)|goroutine \d+ \[|During handling of the above exception|The above exception was |[})\]]+[,;]?$)`)
	exception = regexp.MustCompile(`^(?:Caused by: )?((?:[\w$]+\.)*[A-Z]\w*(?:Exception|Error))\b`)
)

const traceback = "Traceback (most recent call last)"

// suspect is a line that reads like an error, or an access log's of a 5xx answer.
var suspect = regexp.MustCompile(`(?i)error|exception|fail(?:ed|ure|s|ing)?\b|fatal|panic|refused|denied|timed out|timeout|" 5\d\d `)

// Suspect is whether e names no level and reads like an error.
func (e Entry) Suspect() bool { return e.Level == LevelNone && suspect.MatchString(e.Raw) }

// Assembler joins one container's lines into entries.
type Assembler struct {
	cur  *Entry
	open openTrace
	// thrown is the exception the entry's trace names first, its line whole.
	thrown string
}

// openTrace is a trace whose next lines are its own though nothing marks them.
type openTrace int

const (
	noTrace     openTrace = iota
	pythonTrace           // until its exception's line, the first not indented
	goPanic               // until a line that names a level
)

// Add takes the container's next line and answers the entry it ended, if it ended
// one.
func (a *Assembler) Add(at time.Time, line string) (Entry, bool) {
	level, text := parse(line)
	if a.cur != nil && a.continues(level, at, line) {
		a.join(line)
		return Entry{}, false
	}
	done, ok := a.Flush()
	a.cur = &Entry{Time: at, Level: level, Text: text, Raw: cut(line, maxRaw), line: line}
	a.openAt(line)
	return done, ok
}

// Flush ends the entry under way and answers it.
func (a *Assembler) Flush() (Entry, bool) {
	if a.cur == nil {
		return Entry{}, false
	}
	e := *a.cur
	if m := exception.FindStringSubmatch(a.thrown); m != nil {
		switch {
		case strings.HasPrefix(e.Text, traceback):
			e.Text = a.thrown
		case !strings.Contains(e.Text, m[1]):
			e.Text += " " + m[1]
		}
	}
	*a = Assembler{}
	return e, true
}

func (a *Assembler) openAt(line string) {
	switch {
	case strings.HasPrefix(line, traceback):
		a.open = pythonTrace
	case strings.HasPrefix(line, "panic: "), strings.HasPrefix(line, "fatal error: "):
		a.open = goPanic
	}
}

// continues is whether line belongs to the entry under way.
func (a *Assembler) continues(level Level, at time.Time, line string) bool {
	switch {
	case line == "", line[0] == ' ', line[0] == '\t', traceLine.MatchString(line):
		return true
	case a.open == pythonTrace:
		return true
	case strings.HasPrefix(line, traceback), exception.MatchString(line):
		// The trace of the error logged just before it, unless that is a trace itself.
		return a.cur.Level == LevelError && at.Sub(a.cur.Time) < time.Second && !exception.MatchString(a.cur.Raw)
	case a.open == goPanic:
		return level == LevelNone
	}
	return false
}

func (a *Assembler) join(line string) {
	if a.open == pythonTrace && line != "" && line[0] != ' ' && line[0] != '\t' {
		a.open = noTrace
	}
	a.openAt(line)
	if a.thrown == "" && exception.MatchString(line) {
		a.thrown = line
	}
	if len(a.cur.Raw) < maxRaw {
		a.cur.Raw = cut(a.cur.Raw+"\n"+line, maxRaw)
	}
}

// cut is s within n bytes, on a character's boundary.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}
