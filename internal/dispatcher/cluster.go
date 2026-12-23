/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package dispatcher

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
)

// Follow keeps the server's table the one the operator last wrote: the file
// is read at every interval, and a change that parses replaces the table. A
// file that is not there is an empty table, under which every key is
// refused; one that does not parse leaves the last table in place.
func Follow(ctx context.Context, path string, interval time.Duration, s *Server, log *slog.Logger) {
	var last []byte
	read := func() {
		raw, err := os.ReadFile(path) //nolint:gosec // The operator's table, at the path the chart mounts it.
		if err != nil {
			if os.IsNotExist(err) && s.Table() == nil {
				s.SetTable(&Table{})
			}
			return
		}
		if bytes.Equal(raw, last) {
			return
		}
		table, err := ParseTable(raw)
		if err != nil {
			log.Error("the table is not one; the last one stays", "error", err.Error())
			return
		}
		last = raw
		s.SetTable(table)
		log.Info("table read", "callers", len(table.Callers), "tenants", len(table.Tenants))
	}
	read()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			read()
		}
	}
}

// KeepSwept sweeps finished runs at every interval until ctx ends.
func KeepSwept(ctx context.Context, pods PodClient, s *Server, keep, interval time.Duration, log *slog.Logger) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			if swept, err := Sweep(ctx, pods, s.Table(), keep, now); err != nil {
				log.Error("sweeping finished runs", "error", err.Error())
			} else if swept > 0 {
				log.Info("finished runs swept", "pods", swept)
			}
		}
	}
}

// ClusterPods is the PodClient at a cluster.
type ClusterPods struct{ Client kubernetes.Interface }

func (c ClusterPods) Create(ctx context.Context, pod *corev1.Pod) (*corev1.Pod, error) {
	return c.Client.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
}

func (c ClusterPods) Get(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	return c.Client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (c ClusterPods) List(ctx context.Context, namespace string, selector map[string]string) ([]corev1.Pod, error) {
	list, err := c.Client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(selector).String()})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (c ClusterPods) Delete(ctx context.Context, namespace, name string) error {
	return c.Client.CoreV1().Pods(namespace).Delete(ctx, name, metav1.DeleteOptions{})
}

// logLines is how many lines of a log are asked of the API server: more than
// a limit's worth of ordinary lines, and few enough that a long log is not
// read whole each time somebody looks.
const logLines int64 = 4000

// Logs is the end of a container's log, at most limit bytes of it. The API
// server's own byte limit cuts a log at its end, so the cut is made here.
func (c ClusterPods) Logs(ctx context.Context, namespace, name, container string, limit int64) (string, error) {
	lines := logLines
	stream, err := c.Client.CoreV1().Pods(namespace).GetLogs(name, &corev1.PodLogOptions{Container: container, TailLines: &lines}).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = stream.Close() }()
	return lastOf(stream, limit)
}

// lastOf reads all of r and returns its last limit bytes, from the beginning
// of a line where there is one. It holds no more than twice the limit.
func lastOf(r io.Reader, limit int64) (string, error) {
	keep, cut := int(limit), false
	var held []byte
	chunk := make([]byte, 32<<10)
	for {
		n, err := r.Read(chunk)
		held = append(held, chunk[:n]...)
		if len(held) > 2*keep {
			// One byte more than is kept says whether the cut is at a line.
			held, cut = append([]byte(nil), held[len(held)-keep-1:]...), true
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	if len(held) > keep {
		held, cut = held[len(held)-keep-1:], true
	}
	if cut {
		if at := bytes.IndexByte(held, '\n'); at >= 0 && at < len(held)-1 {
			held = held[at+1:]
		} else {
			held = held[len(held)-keep:]
		}
	}
	return strings.ToValidUTF8(string(held), ""), nil
}
