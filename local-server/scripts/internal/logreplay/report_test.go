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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
)

func TestReportEscapesALogLine(t *testing.T) {
	start := now.Add(-2 * time.Hour)
	r := Replayed{Start: start, End: now}
	for i := range 10 {
		r.loud = append(r.loud, logdetect.Entry{Time: start.Add(90 * time.Minute).Add(time.Duration(i) * time.Second), Level: logdetect.LevelError,
			Text: "<script>alert(1)</script>", Raw: "<script>alert(1)</script>"})
	}
	var out bytes.Buffer
	require.NoError(t, Report(&out, []Replayed{r}))
	assert.NotContains(t, out.String(), "<script>alert")
	assert.Contains(t, out.String(), "&lt;script&gt;alert")
}
