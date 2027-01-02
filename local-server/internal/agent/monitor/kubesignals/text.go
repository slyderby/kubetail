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

package kubesignals

import "github.com/kubetail-org/kubetail/local-server/internal/agent/monitor"

// What the cluster names is attacker-controlled text of any length. Each value
// is cut to fit the monitor's bounds as JSON stores it, so a long name or one of
// control characters is stored cut rather than dropping its observation.
const (
	// maxAttributeJSON keeps the four attributes inside the monitor's 4 KiB.
	maxAttributeJSON = 900
	maxDetailJSON    = 1 << 10
)

func cutAttribute(s string) string { return monitor.CutJSON(s, maxAttributeJSON) }

func cutDetail(s string) string { return monitor.CutJSON(s, maxDetailJSON) }
