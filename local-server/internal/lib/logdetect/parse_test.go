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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestParseReadsALinesLevelAndText(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		level      Level
		text       string
	}{
		{"json", `{"level":"error","msg":"dial failed","err":"timeout"}`, LevelError, "dial failed: timeout"},
		{"json with the error in the message", `{"level":"error","msg":"dial failed: timeout","err":"timeout"}`, LevelError, "dial failed: timeout"},
		{"json with an error alone", `{"severity":"ERROR","error":{"type":"X","message":"no rows\nat y"}}`, LevelError, "no rows"},
		{"json with neither", `{"level":"warn","code":1}`, LevelWarn, `{"level":"warn","code":1}`},
		{"json whose info message says error", `{"level":"info","msg":"0 ERROR lines"}`, LevelInfo, "0 ERROR lines"},
		{"json with no level", `{"message":"ERROR boom"}`, LevelError, "ERROR boom"},
		{"pino", `{"level":50,"msg":"boom"}`, LevelError, "boom"},
		{"pino info", `{"level":30,"msg":"0 ERROR lines"}`, LevelInfo, "0 ERROR lines"},
		{"pino warning", `{"level":40,"msg":"slow"}`, LevelWarn, "slow"},
		{"monolog", `{"level":300,"level_name":"WARNING","message":"slow"}`, LevelWarn, "slow"},
		{"another scale", `{"level":0,"msg":"fine"}`, LevelNone, "fine"},
		{"a number as text", `{"level":"50","msg":"boom"}`, LevelError, "boom"},
		{"ecs", `{"log":{"level":"error"},"message":"boom"}`, LevelError, "boom"},
		{"ecs dotted", `{"log.level":"error","log":{"level":"info"},"message":"boom"}`, LevelError, "boom"},
		{"broken json", `{"level":"error"`, LevelNone, `{"level":"error"`},
		{"logfmt", `time=2026 level=error msg="dial \"db\"" err=timeout`, LevelError, `dial "db": timeout`},
		{"logfmt with no message", `level=warn code=1`, LevelWarn, `level=warn code=1`},
		{"logfmt with a level of its own", `level=high ERROR boom`, LevelError, `level=high ERROR boom`},
		{"klog error", `E1231 10:00:00.1 1 a.go:1] boom`, LevelError, `E1231 10:00:00.1 1 a.go:1] boom`},
		{"klog warning", `W1231 10:00:00.1 1 a.go:1] slow`, LevelWarn, `W1231 10:00:00.1 1 a.go:1] slow`},
		{"klog info", `I1231 10:00:00.1 1 a.go:1] ERROR`, LevelInfo, `I1231 10:00:00.1 1 a.go:1] ERROR`},
		{"plain", `2026-12-31 10:00:00 ERROR [main] boom`, LevelError, `2026-12-31 10:00:00 ERROR [main] boom`},
		{"plain info naming an error", `10:00:00 INFO retry after ERROR`, LevelInfo, `10:00:00 INFO retry after ERROR`},
		{"nginx", `2026/12/31 10:00:00 [error] 1#1: refused`, LevelError, `2026/12/31 10:00:00 [error] 1#1: refused`},
		{"lower case with a colon", `app error: refused`, LevelError, `app error: refused`},
		{"exception", `java.lang.IllegalStateException: closed`, LevelError, `java.lang.IllegalStateException: closed`},
		{"panic", `panic: nil map`, LevelError, `panic: nil map`},
		{"access", `10.0.0.1 "GET /errors HTTP/1.1" 200`, LevelNone, `10.0.0.1 "GET /errors HTTP/1.1" 200`},
		{"a level far in", strings.Repeat("x", levelHead) + " ERROR", LevelNone, strings.Repeat("x", levelHead) + " ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			level, text := parse(tc.line)
			assert.Equal(t, tc.level, level)
			assert.Equal(t, tc.text, text)
		})
	}
}

func assemble(lines ...string) []Entry {
	var a Assembler
	var out []Entry
	at := time.Unix(0, 0)
	for _, l := range lines {
		if e, ok := a.Add(at, l); ok {
			out = append(out, e)
		}
	}
	if e, ok := a.Flush(); ok {
		out = append(out, e)
	}
	return out
}

func TestAssemblerJoinsAStackTraceToItsLine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
		texts []string
	}{
		{"java", []string{"ERROR request failed", "java.lang.NullPointerException: x", "\tat a.B(B.java:1)", "Caused by: java.io.IOException: y", "\t... 3 more", "INFO next"},
			[]string{"ERROR request failed java.lang.NullPointerException", "INFO next"}},
		{"exceptions in a row", []string{"TypeError: a", "TypeError: b"}, []string{"TypeError: a", "TypeError: b"}},
		{"java indented", []string{"ERROR request failed", "", "Caused by: java.io.IOException: y", "\tat a.B(B.java:1)", "INFO next"},
			[]string{"ERROR request failed java.io.IOException", "INFO next"}},
		{"python after its error", []string{"ERROR job failed", "Traceback (most recent call last):", `  File "a.py"`, "ValueError: bad", "plain"},
			[]string{"ERROR job failed ValueError", "plain"}},
		{"python alone", []string{"Traceback (most recent call last):", `  File "a.py"`, "ValueError: bad", "plain"},
			[]string{"ValueError: bad", "plain"}},
		{"go panic", []string{"panic: nil map", "", "goroutine 1 [running]:", "main.main()", "\t/a.go:1", "exit status 2", "INFO next"},
			[]string{"panic: nil map", "INFO next"}},
		{"nothing", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var texts []string
			for _, e := range assemble(tc.lines...) {
				texts = append(texts, e.Text)
			}
			assert.Equal(t, tc.texts, texts)
		})
	}
}

func TestAssemblerBoundsAnEntry(t *testing.T) {
	lines := []string{"ERROR é" + strings.Repeat("é", maxRaw)}
	for range 10 {
		lines = append(lines, "\tat a.B")
	}
	es := assemble(lines...)
	assert.Len(t, es, 1)
	assert.LessOrEqual(t, len(es[0].Raw), maxRaw)
}
