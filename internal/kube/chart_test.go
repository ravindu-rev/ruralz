// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// newChart returns a fake API server and the helper's calls on it, made as
// a service account that rules grant.
func newChart(t *testing.T, rules ...kubeapi.Rule) (*kubeapi.Server, *Chart) {
	t.Helper()
	s, err := kubeapi.New(kubeapi.Options{Namespace: "edge"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	dir := t.TempDir()
	if err := s.Account("job", rules...).WriteFiles(dir); err != nil {
		t.Fatal(err)
	}
	env := s.Env()
	client, err := NewInCluster(Options{LookupEnv: func(n string) (string, bool) { v, ok := env[n]; return v, ok }, ServiceAccountDir: dir, UserAgent: "ruralz-control-kube", QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.Chart(map[string]string{"app.kubernetes.io/instance": "r1"})
	if err != nil {
		t.Fatal(err)
	}
	return s, c
}

// TestChartPods: the list selects by label, follows every page and reads
// each pod's identity, address, readiness and init containers.
func TestChartPods(t *testing.T) {
	s, c := newChart(t, kubeapi.Rule{Resource: kubeapi.Pods, Verbs: []string{"list"}})
	labels := map[string]string{"app.kubernetes.io/component": "control"}
	for i := range 2*podPage + 1 {
		s.SetPod(kubeapi.Pod{Name: fmt.Sprintf("p-%03d", i), UID: fmt.Sprintf("u-%d", i), Labels: labels})
	}
	s.SetPod(kubeapi.Pod{Name: "other", UID: "u-other", Labels: map[string]string{"app.kubernetes.io/component": "nodes"}})
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	s.SetPod(kubeapi.Pod{
		Name: "p-000", UID: "u-0", IP: "10.0.0.7", Labels: labels, Ready: true, Deleting: true,
		Init: []kubeapi.Container{
			{Name: "volume", Ended: &kubeapi.Ended{Code: 0, Message: `{"outcome":"join"}`, At: at}},
			{Name: "running again", Restarts: 3, Running: true, Last: &kubeapi.Ended{Code: 1, Message: `{"refused":"x"}`, At: at.Add(time.Second)}},
			{Name: "failed", Restarts: 1, Ended: &kubeapi.Ended{Code: 1, Message: "now", At: at.Add(2 * time.Second)}, Last: &kubeapi.Ended{Code: 0, Message: "before", At: at}},
			{Name: "backing off", Restarts: 1, Last: &kubeapi.Ended{Code: 1, Message: "again", At: at}},
			{Name: "running", Running: true},
			{Name: "waiting"},
		},
	})
	pods, err := c.Pods(t.Context(), "app.kubernetes.io/component=control")
	if err != nil {
		t.Fatal(err)
	}
	if len(pods) != 2*podPage+1 {
		t.Fatalf("%d pods, want every page's %d", len(pods), 2*podPage+1)
	}
	p := pods[0]
	if p.Name != "p-000" || p.UID != "u-0" || p.IP != "10.0.0.7" || !p.Ready || !p.Deleting {
		t.Errorf("the pod = %+v", p)
	}
	want := map[string]InitContainer{
		"volume":        {Done: true, Finished: at, Message: `{"outcome":"join"}`},
		"running again": {Run: 3, Finished: at.Add(time.Second), Message: `{"refused":"x"}`},
		"failed":        {Run: 2, Finished: at.Add(2 * time.Second), Message: "now"},
		"backing off":   {Run: 2, Finished: at, Message: "again"},
		"running":       {},
		"waiting":       {},
	}
	if !maps.EqualFunc(p.Init, want, func(a, b InitContainer) bool {
		same := a.Finished.Equal(b.Finished)
		a.Finished, b.Finished = time.Time{}, time.Time{}
		return same && a == b
	}) {
		t.Errorf("init containers = %+v, want %+v", p.Init, want)
	}
	if q := pods[1]; q.Ready || q.Deleting || q.IP != "" || len(q.Init) != 0 {
		t.Errorf("a pod without a status = %+v", q)
	}
	lists := 0
	for _, r := range s.Requests() {
		if r.Verb == "list" {
			lists++
		}
		if r.UserAgent != "ruralz-control-kube" {
			t.Errorf("the User-Agent is %q, want that of the client's options", r.UserAgent)
		}
	}
	if lists != 3 {
		t.Errorf("%d list requests, want one a page", lists)
	}
}

// TestChartObjects: a ConfigMap and a Secret are created with the chart's
// labels, updated at the version read with their other fields kept, and
// read back.
func TestChartObjects(t *testing.T) {
	for _, tc := range []struct {
		kind     Kind
		resource string
	}{{KindConfigMap, kubeapi.ConfigMaps}, {KindSecret, kubeapi.Secrets}} {
		t.Run(string(tc.kind), func(t *testing.T) {
			s, c := newChart(t, kubeapi.All())
			o, err := c.Get(t.Context(), tc.kind, "pins")
			if err != nil || o.Exists() || o.Data == nil || o.Name != "pins" || o.Kind != tc.kind {
				t.Fatalf("Get of an absent object = %+v, %v; want one that does not exist", o, err)
			}
			o.Data["a"] = "1"
			o, err = c.Put(t.Context(), o)
			if err != nil || !o.Exists() || o.Data["a"] != "1" {
				t.Fatalf("Put = %+v, %v", o, err)
			}
			raw, _ := s.Object(tc.resource, "pins")
			meta, _ := raw["metadata"].(map[string]any)
			labels, _ := meta["labels"].(map[string]any)
			if labels["app.kubernetes.io/instance"] != "r1" {
				t.Errorf("the created object's labels = %v", labels)
			}
			// An update keeps the fields it did not set.
			o.Data["b"] = "2"
			if o, err = c.Put(t.Context(), o); err != nil {
				t.Fatal(err)
			}
			if got, _ := s.Data(tc.resource, "pins"); got["a"] != "1" || got["b"] != "2" || len(got) != 2 {
				t.Errorf("the updated data = %v", got)
			}
			raw, _ = s.Object(tc.resource, "pins")
			meta, _ = raw["metadata"].(map[string]any)
			if labels, _ := meta["labels"].(map[string]any); labels["app.kubernetes.io/instance"] != "r1" {
				t.Errorf("the update dropped the labels: %v", labels)
			}
			delete(o.Data, "a")
			if _, err := c.Put(t.Context(), o); err != nil {
				t.Fatal(err)
			}
			if got, err := c.Get(t.Context(), tc.kind, "pins"); err != nil || !got.Exists() || len(got.Data) != 1 || got.Data["b"] != "2" {
				t.Errorf("Get after the update = %+v, %v", got, err)
			}
		})
	}
}

// TestChartConflicts: a write over an object that another writer changed,
// created or deleted since the read is ErrConflict and changes nothing.
func TestChartConflicts(t *testing.T) {
	for _, tc := range []struct {
		kind     Kind
		resource string
	}{{KindConfigMap, kubeapi.ConfigMaps}, {KindSecret, kubeapi.Secrets}} {
		t.Run(string(tc.kind), func(t *testing.T) {
			s, c := newChart(t, kubeapi.All())
			absent, err := c.Get(t.Context(), tc.kind, "o")
			if err != nil {
				t.Fatal(err)
			}
			s.SetData(tc.resource, "o", map[string]string{"k": "theirs"})
			absent.Data["k"] = "mine"
			if _, err := c.Put(t.Context(), absent); !errors.Is(err, ErrConflict) {
				t.Errorf("a create over an object created meanwhile = %v, want ErrConflict", err)
			}
			read, err := c.Get(t.Context(), tc.kind, "o")
			if err != nil {
				t.Fatal(err)
			}
			s.SetData(tc.resource, "o", map[string]string{"k": "theirs again"})
			read.Data["k"] = "mine"
			if _, err := c.Put(t.Context(), read); !errors.Is(err, ErrConflict) {
				t.Errorf("an update of a changed object = %v, want ErrConflict", err)
			}
			if got, _ := s.Data(tc.resource, "o"); got["k"] != "theirs again" {
				t.Errorf("the refused writes changed the object: %v", got)
			}
			if read, err = c.Get(t.Context(), tc.kind, "o"); err != nil {
				t.Fatal(err)
			}
			s.Delete(tc.resource, "o")
			if _, err := c.Put(t.Context(), read); !errors.Is(err, ErrConflict) {
				t.Errorf("an update of a deleted object = %v, want ErrConflict", err)
			}
		})
	}
}

// TestChartFailures: each failure names the call and a fixed reason, never
// the server's message.
func TestChartFailures(t *testing.T) {
	calls := map[string]func(ctx context.Context, c *Chart) error{
		"list pods": func(ctx context.Context, c *Chart) error { _, err := c.Pods(ctx, "a=b"); return err },
		"get kubernetes Secret edge/o": func(ctx context.Context, c *Chart) error {
			_, err := c.Get(ctx, KindSecret, "o")
			return err
		},
		"create kubernetes ConfigMap edge/o": func(ctx context.Context, c *Chart) error {
			_, err := c.Put(ctx, DataObject{Kind: KindConfigMap, Name: "o"})
			return err
		},
	}
	verbs := map[string][3]string{
		"list pods":                          {"list", kubeapi.Pods, "list kubernetes pods"},
		"get kubernetes Secret edge/o":       {"get", kubeapi.Secrets, "get kubernetes Secret edge/o"},
		"create kubernetes ConfigMap edge/o": {"create", kubeapi.ConfigMaps, "create kubernetes ConfigMap edge/o"},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			v := verbs[name]
			_, forbidden := newChart(t)
			if err := call(t.Context(), forbidden); err == nil || !strings.Contains(err.Error(), "may not "+v[2]) {
				t.Errorf("without a grant: %v, want %q", err, "may not "+v[2])
			}
			s, c := newChart(t, kubeapi.All())
			s.Fail(1, v[0], v[1], "", http.StatusInternalServerError)
			if err := call(t.Context(), c); err == nil || !strings.Contains(err.Error(), "answered 500") || !strings.Contains(err.Error(), v[2]) || strings.Contains(err.Error(), "injected") {
				t.Errorf("a server error = %v, want the status and the call", err)
			}
			s.Fail(1, v[0], v[1], "", http.StatusUnauthorized)
			if err := call(t.Context(), c); err == nil || !strings.Contains(err.Error(), "refused the service account's token") {
				t.Errorf("an unauthorized call = %v", err)
			}
			s.Close()
			if err := call(t.Context(), c); err == nil || !strings.Contains(err.Error(), v[2]) {
				t.Errorf("a stopped API server = %v, want an error naming the call", err)
			}
		})
	}
}
