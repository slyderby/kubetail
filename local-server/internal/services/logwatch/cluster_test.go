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

package logwatch

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/kubetail-org/kubetail/local-server/internal/services/cluster/clustertest"
)

// object is an object as its watch brings it, controlled by owner unless that is "".
func object(apiVersion, kind, name, owner string) map[string]any {
	meta := map[string]any{"uid": name, "namespace": "shop", "name": name}
	if owner != "" {
		meta["ownerReferences"] = []any{map[string]any{"apiVersion": "apps/v1", "kind": "Owner", "name": owner, "uid": owner, "controller": true}}
	}
	return map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta}
}

func TestTheServicesAreTheWorkloadsThatRunUntilStoppedAndHaveAPod(t *testing.T) {
	store := clustertest.NewStore(t)
	for _, o := range []map[string]any{
		object("apps/v1", "Deployment", "web", ""),
		object("apps/v1", "ReplicaSet", "web-1", "web"),
		object("v1", "Pod", "web-1-a", "web-1"),
		object("v1", "Pod", "web-1-b", "web-1"),
		object("apps/v1", "StatefulSet", "db", "a-custom-resource"),
		object("v1", "Pod", "db-0", "db"),
		object("apps/v1", "DaemonSet", "agent", ""),
		object("v1", "Pod", "agent-a", "agent"),
		object("apps/v1", "Deployment", "at-zero", ""),
		object("apps/v1", "ReplicaSet", "at-zero-1", "at-zero"),
		object("apps/v1", "ReplicaSet", "alone", ""),
		object("v1", "Pod", "alone-a", "alone"),
		object("batch/v1", "Job", "backup", ""),
		object("v1", "Pod", "backup-a", "backup"),
		object("v1", "Pod", "bare", ""),
	} {
		store.Apply(t, o)
	}
	assert.Equal(t, [][]any{{"DaemonSet", "shop", "agent", "agent"}, {"StatefulSet", "shop", "db", "db"}, {"Deployment", "shop", "web", "web"}}, store.Query(t, servicesSQL))
	assert.Zero(t, store.BodyCalls(), "a look decompresses no object")
}
