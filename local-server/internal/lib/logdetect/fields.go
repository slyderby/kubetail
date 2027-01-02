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
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Field is one value an entry names, or one of its text that has a form of its own.
type Field struct{ Name, Value string }

const (
	// maxFields is the most fields of an entry, and maxFieldValue the longest value of one,
	// in bytes.
	maxFields     = 30
	maxFieldValue = 200
	// maxFieldDepth is how many objects deep a JSON line's fields are looked for.
	maxFieldDepth = 3
)

// The fields found by the form of their value, under the name of its mask.
var textFields = []struct {
	name string
	re   *regexp.Regexp
}{
	{"ip", regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b|(?i)\b(?:[0-9a-f]{1,4}:){4,7}[0-9a-f]{1,4}\b`)},
	{"email", regexp.MustCompile(`[\w.+-]+@[\w-]+(?:\.[\w-]+)+`)},
}

var (
	logfmtField = regexp.MustCompile(`(?:^|\s)([A-Za-z_][\w.-]*)=("(?:[^"\\]|\\.)*"|[^\s"]+)`)
	timeKey     = regexp.MustCompile(`(?i)^@?(?:t|ts|time|timestamp|date|datetime)$`)
	// caller is a field that tells who or what an entry is about, which the same entry is
	// counted by.
	caller = regexp.MustCompile(`(?i)user|account|customer|client|tenant|member|email|phone|login|session|device|remote|host|(?:^|[._-])(?:ip|addr|address|sub|uid)$|[a-z]IP$`)
)

// fieldsOf is the fields of an entry by its first line, those that tell who it is about first.
func fieldsOf(line string) []Field {
	var out []Field
	add := func(name, value string) {
		if value = strings.TrimSpace(value); value != "" && len(value) <= maxFieldValue && len(name) <= maxFieldName &&
			!slices.ContainsFunc(out, func(f Field) bool { return f.Name == name }) {
			out = append(out, Field{name, value})
		}
	}
	var raw map[string]any
	if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &raw) == nil {
		jsonFields("", raw, 1, add)
	} else if logfmtLevel.MatchString(line) {
		for _, m := range logfmtField.FindAllStringSubmatch(line, -1) {
			if value, err := strconv.Unquote(m[2]); err == nil {
				m[2] = value
			}
			if !reserved(m[1]) {
				add(m[1], m[2])
			}
		}
	}
	for _, f := range textFields {
		add(f.name, f.re.FindString(line))
	}
	slices.SortStableFunc(out, func(a, b Field) int { return callerRank(a) - callerRank(b) })
	return out[:min(len(out), maxFields)]
}

func callerRank(f Field) int {
	if caller.MatchString(f.Name) {
		return 0
	}
	return 1
}

// jsonFields adds the texts and numbers of object, each by its keys joined with dots.
func jsonFields(prefix string, object map[string]any, depth int, add func(name, value string)) {
	for _, key := range slices.Sorted(maps.Keys(object)) {
		if prefix == "" && reserved(key) {
			continue
		}
		switch v := object[key].(type) {
		case string:
			add(prefix+key, v)
		case float64:
			add(prefix+key, strconv.FormatFloat(v, 'f', -1, 64))
		case map[string]any:
			if depth < maxFieldDepth {
				jsonFields(prefix+key+".", v, depth+1, add)
			}
		}
	}
}

// reserved is whether a field named key is the entry's time, level, message or error.
func reserved(key string) bool {
	key = strings.ToLower(key)
	return timeKey.MatchString(key) || slices.Contains(levelKeys, key) || slices.Contains(messageKeys, key) || slices.Contains(errorKeys, key)
}

// names is the names of fields, never nil.
func names(fields []Field) []string {
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, f.Name)
	}
	return out
}
