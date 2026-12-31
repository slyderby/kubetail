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

// Package logdetect finds failures in one service's log lines, with no model: an
// error pattern the service never wrote before, and a burst of errors past its
// usual most. It knows no source of lines: the caller hands it each container's
// lines, already free of control sequences, and the service's entries in order of
// time.
package logdetect

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// Level is how loud a line says it is.
type Level int

const (
	LevelNone  Level = iota // the line names no level
	LevelInfo               // any level below a warning
	LevelWarn               // a warning
	LevelError              // an error or worse
)

// levelWords is each spelling of a level, in lower case.
var levelWords = map[string]Level{
	"trace": LevelInfo, "debug": LevelInfo, "dbug": LevelInfo, "verbose": LevelInfo,
	"info": LevelInfo, "information": LevelInfo, "notice": LevelInfo,
	"warn": LevelWarn, "warning": LevelWarn,
	"error": LevelError, "err": LevelError, "eror": LevelError, "severe": LevelError,
	"critical": LevelError, "crit": LevelError, "fatal": LevelError, "panic": LevelError,
	"dpanic": LevelError, "alert": LevelError, "emerg": LevelError, "emergency": LevelError,
}

// levelHead is how much of a plain line is searched for its level: past it, a word
// such as ERROR is the message's own.
const levelHead = 160

var (
	klogLine    = regexp.MustCompile(`^([IWEF])\d{4} \d{2}:\d{2}:\d{2}`)
	logfmtLevel = regexp.MustCompile(`(?i)(?:^|\s)(?:level|lvl|severity|loglevel)="?([a-z]+)`)
	logfmtMsg   = regexp.MustCompile(`(?:^|\s)(?:msg|message)=("(?:[^"\\]|\\.)*"|\S+)`)
	logfmtErr   = regexp.MustCompile(`(?:^|\s)(?:err|error)=("(?:[^"\\]|\\.)*"|\S+)`)
	// plainLevel is an upper-case level, a bracketed one in either case, or one a
	// colon follows near the line's start.
	plainLevel = regexp.MustCompile(`\b(TRACE|DEBUG|INFO|NOTICE|WARN|WARNING|ERROR|ERR|SEVERE|CRITICAL|CRIT|FATAL|PANIC|ALERT|EMERG)\b` +
		`|[\[(<](?i:(trace|debug|info|notice|warn|warning|error|err|severe|critical|crit|fatal|panic|alert|emerg))[\])>]` +
		`|^(?:\S+ ){0,3}(?i:(info|debug|warning|warn|error|fatal|panic)):`)
	// thrown is a line that opens with an exception's type, or a runtime's words for
	// a crash.
	thrown = regexp.MustCompile(`^(?:panic: |fatal error: |Traceback \(most recent call last\)|Exception in thread |Unhandled |Uncaught |(?:[\w$]+\.)*[A-Z]\w*(?:Exception|Error)\b(?::|$))`)
)

// The keys a JSON line names its level, message and error under, in order.
var (
	levelKeys   = []string{"level_name", "levelname", "level", "severity", "severity_text", "severitytext", "lvl", "loglevel", "log_level", "log.level", "@level", "@l"}
	messageKeys = []string{"@mt", "msg", "message", "@m", "@message", "event", "text", "log"}
	errorKeys   = []string{"err", "error", "exception", "exc_info", "stack_trace", "stack", "@x"}
)

// parse is a line's level and the text its pattern is made of: the message and the
// error of a structured line, a plain line whole.
func parse(line string) (Level, string) {
	if strings.HasPrefix(line, "{") {
		if level, text, ok := parseJSON(line); ok {
			return level, text
		}
	}
	if m := klogLine.FindStringSubmatch(line); m != nil {
		switch m[1] {
		case "I":
			return LevelInfo, line
		case "W":
			return LevelWarn, line
		}
		return LevelError, line
	}
	if m := logfmtLevel.FindStringSubmatch(line); m != nil {
		if level, ok := levelWords[strings.ToLower(m[1])]; ok {
			return level, logfmtText(line)
		}
	}
	if m := plainLevel.FindStringSubmatch(line[:min(len(line), levelHead)]); m != nil {
		return levelWords[strings.ToLower(m[1]+m[2]+m[3])], line
	}
	if thrown.MatchString(line) {
		return LevelError, line
	}
	return LevelNone, line
}

func parseJSON(line string) (Level, string, bool) {
	var raw map[string]any
	if json.Unmarshal([]byte(line), &raw) != nil {
		return LevelNone, "", false
	}
	fields := make(map[string]any, len(raw))
	for k, v := range raw {
		fields[strings.ToLower(k)] = v
	}
	if log, ok := fields["log"].(map[string]any); ok {
		if _, ok := fields["log.level"]; !ok {
			fields["log.level"] = log["level"]
		}
		delete(fields, "log")
	}
	level := LevelNone
	for _, k := range levelKeys {
		if level = levelOf(fields[k]); level != LevelNone {
			break
		}
	}
	text, failure := firstText(fields, messageKeys), firstText(fields, errorKeys)
	switch {
	case text == "" && failure == "":
		return level, line, true
	case text == "":
		text = failure
	case !strings.Contains(text, failure):
		text += ": " + failure
	}
	if level == LevelNone {
		// The message may be a plain line some collector wrapped.
		level, _ = parse(strings.TrimPrefix(text, "{"))
	}
	return level, text, true
}

// levelOf reads a level's word, or its number as pino (50 is an error) or monolog
// (400) writes it.
func levelOf(v any) Level {
	switch v := v.(type) {
	case string:
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			return levelOf(n)
		}
		return levelWords[strings.ToLower(v)]
	case float64:
		switch {
		case v < 10:
			return LevelNone // a scale of another logger's
		case v >= 400, v >= 50 && v < 100:
			return LevelError
		case v >= 300, v >= 40 && v < 50:
			return LevelWarn
		}
		return LevelInfo
	}
	return LevelNone
}

// firstText is the first line of the first of keys that holds text, or that holds
// an object with a message or a type.
func firstText(fields map[string]any, keys []string) string {
	for _, k := range keys {
		switch v := fields[k].(type) {
		case string:
			if s := firstLine(v); s != "" {
				return s
			}
		case map[string]any:
			for _, inner := range []string{"message", "msg", "type", "name"} {
				if s, ok := v[inner].(string); ok && s != "" {
					return firstLine(s)
				}
			}
		}
	}
	return ""
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(s)
}

// logfmtText is a logfmt line's message and error, or the line whole when it names
// neither.
func logfmtText(line string) string {
	var parts []string
	for _, re := range []*regexp.Regexp{logfmtMsg, logfmtErr} {
		if m := re.FindStringSubmatch(line); m != nil {
			s := m[1]
			if u, err := strconv.Unquote(s); err == nil {
				s = u
			}
			parts = append(parts, firstLine(s))
		}
	}
	if len(parts) == 0 {
		return line
	}
	return strings.Join(parts, ": ")
}
