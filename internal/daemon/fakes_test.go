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
	"sync"

	"k8s.io/apimachinery/pkg/util/sets"
)

// FakePodSource replays a fixed script of events for tests, then either closes
// the channel (CloseAfterScript) or leaves it open until ctx ends.
type FakePodSource struct {
	Script           []PodEvent
	CloseAfterScript bool

	mu         sync.Mutex
	watchCalls int
}

// WatchCalls returns how many times Watch has been invoked.
func (f *FakePodSource) WatchCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.watchCalls
}

// Watch emits the script on a buffered channel, then either closes it
// (CloseAfterScript) or leaves it open until ctx ends.
func (f *FakePodSource) Watch(ctx context.Context) (<-chan PodEvent, error) {
	f.mu.Lock()
	f.watchCalls++
	f.mu.Unlock()

	ch := make(chan PodEvent, len(f.Script))
	for _, ev := range f.Script {
		ch <- ev
	}
	if f.CloseAfterScript {
		close(ch)
		return ch, nil
	}
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

// FakeConditionWriter records the published conditions for tests. Last models
// the Node's owned condition set: Sync replaces it with the apply set (desired
// + pending types carried over unchanged), mirroring SSA prune-by-omission.
type FakeConditionWriter struct {
	mu          sync.Mutex
	Last        map[string]DesiredCondition
	LastPending sets.Set[string]
	Calls       int
	ForceCalls  int
	FailWith    error
}

// NewFakeConditionWriter returns an empty fake writer.
func NewFakeConditionWriter() *FakeConditionWriter {
	return &FakeConditionWriter{Last: map[string]DesiredCondition{}}
}

// ForceNextSync records the call.
func (f *FakeConditionWriter) ForceNextSync() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ForceCalls++
}

// SetFailWith updates FailWith safely across goroutines.
func (f *FakeConditionWriter) SetFailWith(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.FailWith = err
}

// CallCount returns Calls under the lock.
func (f *FakeConditionWriter) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Calls
}

// ForceCallCount returns ForceCalls under the lock.
func (f *FakeConditionWriter) ForceCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ForceCalls
}

// PendingHas reports whether the last Sync passed condType as pending.
func (f *FakeConditionWriter) PendingHas(condType string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.LastPending.Has(condType)
}

// Sync replaces the recorded set with desired plus any pending types that were
// already published (carried over unchanged); everything else is pruned.
func (f *FakeConditionWriter) Sync(_ context.Context, desired []DesiredCondition, pending sets.Set[string]) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls++
	if f.FailWith != nil {
		return f.FailWith
	}
	f.LastPending = pending.Clone()
	next := make(map[string]DesiredCondition, len(desired)+len(pending))
	for _, d := range desired {
		next[d.Type] = d
	}
	for t := range pending {
		if _, dup := next[t]; dup {
			continue
		}
		if prev, ok := f.Last[t]; ok {
			next[t] = prev
		}
	}
	f.Last = next
	return nil
}

// Get returns the last recorded desired condition of a type.
func (f *FakeConditionWriter) Get(condType string) (DesiredCondition, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.Last[condType]
	return d, ok
}
