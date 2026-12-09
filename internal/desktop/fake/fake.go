// Copyright 2023 Paolo Fabio Zaino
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

// Package fake provides a controllable desktop.Backend for deterministic tests.
package fake

import (
	"context"
	"sync"

	"github.com/pzaino/RBee/internal/desktop"
)

// OperationName identifies a recorded backend operation.
type OperationName string

const (
	OpInfo     OperationName = "info"
	OpPosition OperationName = "position"
	OpMove     OperationName = "move"
	OpClick    OperationName = "click"
	OpScroll   OperationName = "scroll"
	OpType     OperationName = "type"
	OpKeyTap   OperationName = "key_tap"
	OpCleanup  OperationName = "cleanup"
)

// Operation is one recorded backend call.
type Operation struct {
	Name   OperationName
	Point  desktop.Point
	Button desktop.Button
	DX     int
	DY     int
	Text   string
	Key    string
}

var _ desktop.Backend = (*Backend)(nil)

// Backend records calls and supports deterministic blocking and failure
// injection. It is safe for concurrent use.
type Backend struct {
	mu         sync.Mutex
	operations []Operation
	info       desktop.Info
	position   desktop.Point
	failures   map[OperationName]error
	blocks     map[OperationName]*Block
}

// New returns an empty fake backend.
func New() *Backend {
	return &Backend{
		failures: make(map[OperationName]error),
		blocks:   make(map[OperationName]*Block),
	}
}

// SetInfo sets the value returned by Info.
func (b *Backend) SetInfo(info desktop.Info) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.info = info
}

// SetPosition sets the value returned by Position.
func (b *Backend) SetPosition(position desktop.Point) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.position = position
}

// FailNext makes the next call to op return err. A nil error clears a pending
// failure for op.
func (b *Backend) FailNext(op OperationName, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		delete(b.failures, op)
		return
	}
	b.failures[op] = err
}

// BlockNext makes the next call to op signal Started and wait for Release or
// context cancellation. Only one block is retained per operation; registering
// another replaces the previous one.
func (b *Backend) BlockNext(op OperationName) *Block {
	block := &Block{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.blocks[op] = block
	return block
}

// Operations returns a copy of the recorded operations in call order.
func (b *Backend) Operations() []Operation {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Operation(nil), b.operations...)
}

// Block controls one blocked operation.
type Block struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

// Started is closed when the blocked operation begins.
func (bl *Block) Started() <-chan struct{} {
	return bl.started
}

// Release unblocks the operation. It is safe to call more than once.
func (bl *Block) Release() {
	bl.once.Do(func() {
		close(bl.release)
	})
}

func (b *Backend) begin(ctx context.Context, op Operation) error {
	if ctx == nil {
		ctx = context.Background()
	}

	b.mu.Lock()
	b.operations = append(b.operations, op)
	block := b.blocks[op.Name]
	if block != nil {
		delete(b.blocks, op.Name)
	}
	injected := b.failures[op.Name]
	if injected != nil {
		delete(b.failures, op.Name)
	}
	b.mu.Unlock()

	if block != nil {
		close(block.started)
		select {
		case <-block.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if injected != nil {
		return injected
	}
	return nil
}

// Info records and resolves an Info call.
func (b *Backend) Info(ctx context.Context) (desktop.Info, error) {
	if err := b.begin(ctx, Operation{Name: OpInfo}); err != nil {
		return desktop.Info{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.info, nil
}

// Position records and resolves a Position call.
func (b *Backend) Position(ctx context.Context) (desktop.Point, error) {
	if err := b.begin(ctx, Operation{Name: OpPosition}); err != nil {
		return desktop.Point{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.position, nil
}

// Move records a Move call.
func (b *Backend) Move(ctx context.Context, target desktop.Point) error {
	return b.begin(ctx, Operation{Name: OpMove, Point: target})
}

// Click records a Click call.
func (b *Backend) Click(ctx context.Context, button desktop.Button) error {
	return b.begin(ctx, Operation{Name: OpClick, Button: button})
}

// Scroll records a Scroll call.
func (b *Backend) Scroll(ctx context.Context, dx, dy int) error {
	return b.begin(ctx, Operation{Name: OpScroll, DX: dx, DY: dy})
}

// Type records a Type call.
func (b *Backend) Type(ctx context.Context, text string) error {
	return b.begin(ctx, Operation{Name: OpType, Text: text})
}

// KeyTap records a KeyTap call.
func (b *Backend) KeyTap(ctx context.Context, key string) error {
	return b.begin(ctx, Operation{Name: OpKeyTap, Key: key})
}

// Cleanup records a Cleanup call.
func (b *Backend) Cleanup(ctx context.Context) error {
	return b.begin(ctx, Operation{Name: OpCleanup})
}
