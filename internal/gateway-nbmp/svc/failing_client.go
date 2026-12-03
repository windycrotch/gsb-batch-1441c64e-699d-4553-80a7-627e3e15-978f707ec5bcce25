/*
Copyright 2022-2025 The nagare media authors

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

package svc

import (
	"context"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	enginev1 "github.com/nagare-media/engine/api/v1alpha1"
)

// failingClient wraps a controller-runtime client and can be configured to fail specific write operations. It is a
// local stand-in for a Kubernetes API server that rejects a request midway through a multi-object update, which is the
// condition the rollback logic must handle. All operations are guarded by a mutex so failure rules can be changed from
// another goroutine while the service is running.
type failingClient struct {
	client.Client
	mu sync.Mutex

	// failOn is consulted for every mutating operation. When it returns an error, that error is returned instead of
	// performing the operation. Returning nil lets the operation proceed.
	failOn func(verb string, obj client.Object) error
}

func newFailingClient(inner client.Client) *failingClient {
	return &failingClient{Client: inner}
}

func (c *failingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := c.intercept(verbCreate, obj); err != nil {
		return err
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c *failingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := c.intercept(verbUpdate, obj); err != nil {
		return err
	}
	return c.Client.Update(ctx, obj, opts...)
}

func (c *failingClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if err := c.intercept(verbDelete, obj); err != nil {
		return err
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func (c *failingClient) DeleteAllOf(ctx context.Context, obj client.Object, opts ...client.DeleteAllOfOption) error {
	if err := c.intercept(verbDeleteAllOf, obj); err != nil {
		return err
	}
	return c.Client.DeleteAllOf(ctx, obj, opts...)
}

func (c *failingClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := c.intercept(verbPatch, obj); err != nil {
		return err
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func (c *failingClient) intercept(verb string, obj client.Object) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failOn != nil {
		return c.failOn(verb, obj)
	}
	return nil
}

func (c *failingClient) setFailureRule(rule func(verb string, obj client.Object) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failOn = rule
}

// failOnce installs a rule that fails the first operation matching predicate and then clears itself.
func (c *failingClient) failOnce(predicate func(verb string, obj client.Object) bool, err error) {
	c.setFailureRule(func(verb string, obj client.Object) error {
		if predicate(verb, obj) {
			c.failOn = nil
			return err
		}
		return nil
	})
}

const (
	verbCreate      = "create"
	verbUpdate      = "update"
	verbDelete      = "delete"
	verbDeleteAllOf = "deleteallof"
	verbPatch       = "patch"
)

// namedTask returns a predicate matching a Task operation on the given name.
func namedTask(name string) func(verb string, obj client.Object) bool {
	return func(verb string, obj client.Object) bool {
		t, ok := obj.(*enginev1.Task)
		return ok && t.Name == name
	}
}

// anyTask matches every Task operation.
func anyTask() func(verb string, obj client.Object) bool {
	return func(verb string, obj client.Object) bool {
		_, ok := obj.(*enginev1.Task)
		return ok
	}
}

func newServerError() error {
	return apierrors.NewInternalError(assertedError("injected failure"))
}

type assertedError string

func (e assertedError) Error() string { return string(e) }
