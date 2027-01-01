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

//go:build ignore

// Runs the log detector over the logs a cluster still holds, to show how many
// findings it would have made and let the user judge them:
//
//	go -C local-server run ./scripts/replay-logs.go -context <kube context> -dir <new folder>
//
// It reads with kubectl and changes nothing in the cluster. It picks the workloads
// that write the most errors, or reads those -only names. Every name and line stays
// in the folder, readable by its owner alone; what it prints is numbers. Without
// -context it replays the folder again. Delete the folder to delete the logs.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/kubetail-org/kubetail/local-server/scripts/internal/logreplay"
)

// infrastructure is the namespaces that hold the cluster's own parts.
const infrastructure = "kube-system,kube-public,kube-node-lease,amazon-cloudwatch,amazon-guardduty,argocd,cert-manager," +
	"external-dns,external-secrets,flux-system,gatekeeper-system,ingress-nginx,istio-system,karpenter,keda,kyverno," +
	"logging,loki,monitoring,observability,prometheus,velero"

func main() {
	kubeContext := flag.String("context", "", "the kube context to read; empty replays what -dir holds")
	dir := flag.String("dir", "", "the folder the logs and the report are kept in")
	services := flag.Int("services", 5, "how many workloads to read")
	skip := flag.String("skip-namespaces", infrastructure, "namespaces to leave out")
	only := flag.String("only", "", "namespace/name of the workloads to read, separated by commas")
	except := flag.String("except", "", "folders of earlier replays whose workloads to leave out, separated by commas")
	minSpan := flag.Duration("min-span", 6*time.Hour, "pass over a workload whose log holds less")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	o := logreplay.FetchOptions{Dir: *dir, Services: *services, SkipNamespaces: list(*skip), Only: list(*only), MinSpan: *minSpan}
	if err := run(ctx, *kubeContext, list(*except), o); err != nil {
		fmt.Fprintln(os.Stderr, "replay-logs:", err)
		os.Exit(1)
	}
}

func list(s string) []string { return strings.FieldsFunc(s, func(r rune) bool { return r == ',' }) }

func run(ctx context.Context, kubeContext string, except []string, o logreplay.FetchOptions) error {
	if o.Dir == "" {
		return fmt.Errorf("-dir is required")
	}
	for _, dir := range except {
		saved, err := logreplay.ReadSaved(dir)
		if err != nil {
			return err
		}
		o.Except = append(o.Except, saved.Services...)
	}
	if kubeContext != "" {
		if err := os.MkdirAll(filepath.Dir(o.Dir), 0o700); err != nil {
			return err
		}
		// A folder of its own, so an earlier replay is never overwritten.
		if err := os.Mkdir(o.Dir, 0o700); err != nil {
			return err
		}
		saved, n, err := logreplay.Fetch(ctx, logreplay.NewKubectl(kubeContext), o, time.Now)
		if err != nil {
			return err
		}
		fmt.Printf("workloads %d, with errors %d, log too short %d, logs unread %d, kept %d\n",
			n.Workloads, n.WithError, n.TooShort, n.Failed, len(saved.Services))
		fmt.Printf("sampled entries %d, with no level %d, of them like an error %d; workloads with such errors alone %d\n\n",
			n.Sampled, n.NoLevel, n.Suspects, n.Silent)
	}
	replayed, err := logreplay.Load(o.Dir)
	if err != nil {
		return err
	}
	logreplay.Print(os.Stdout, replayed)
	report := filepath.Join(o.Dir, "report.html")
	f, err := os.OpenFile(report, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := logreplay.Report(f, replayed); err != nil {
		_ = f.Close()
		return err
	}
	fmt.Println("\nreport:", report)
	return f.Close()
}
