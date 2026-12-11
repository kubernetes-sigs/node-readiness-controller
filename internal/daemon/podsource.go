/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package daemon

import (
	"context"

	corev1 "k8s.io/api/core/v1"
)

// EventType mirrors the Kubelet PodsAPI WatchPods event kinds so the core
// daemon logic stays decoupled from the gRPC proto package version.
type EventType int

const (
	// EventAdded is a pod appearing in the kubelet cache.
	EventAdded EventType = iota
	// EventModified is a pod state change.
	EventModified
	// EventDeleted is a pod leaving the kubelet cache.
	EventDeleted
	// EventInitialSyncComplete signals the initial set has been fully delivered.
	// The daemon must not assert any condition before observing this.
	EventInitialSyncComplete
)

func (e EventType) String() string {
	switch e {
	case EventAdded:
		return "ADDED"
	case EventModified:
		return "MODIFIED"
	case EventDeleted:
		return "DELETED"
	case EventInitialSyncComplete:
		return "INITIAL_SYNC_COMPLETE"
	default:
		return "UNKNOWN"
	}
}

// PodEvent is a single node-local pod update. Pod is nil for
// EventInitialSyncComplete.
type PodEvent struct {
	Type EventType
	Pod  *corev1.Pod
}

// PodSource streams node-local pod events from Kubelet's PodsAPI WatchPods
// stream.
//
// Watch returns a channel that is closed when the stream ends (ctx cancelled or
// terminal error). On reconnect, the stream replays an initial ADDED burst
// followed by EventInitialSyncComplete so the daemon re-gates assertions.
type PodSource interface {
	Watch(ctx context.Context) (<-chan PodEvent, error)
}
