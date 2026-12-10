package treesitter

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPureGoTSParser_ConstructsAndPositions(t *testing.T) {
	pool := NewPool(DefaultPoolOptions())
	defer pool.Close()

	cases := []struct {
		name string
		lang string
		src  string
	}{
		{
			name: "generics_interfaces_enums_namespaces",
			lang: "ts",
			src: `
import type { Foo, Bar as Baz } from "./types";
import * as ns from "./ns";

export interface Repo<T> extends BaseRepo {
  find(id: string): Promise<T>;
  readonly count: number;
}

export type Handler<T = string> = (input: T) => Promise<void>;

export enum Status {
  Pending = 0,
  Done = 1,
}

export namespace Core {
  export function helper(x: number): number {
    const re = /foo\/bar\/[a-z]+/gi;
    const msg = ` + "`val=${re.test('foo/bar/a')}`" + `;
    return msg.length + x;
  }
}
`,
		},
		{
			name: "tsx_generic_arrow_and_jsx",
			lang: "tsx",
			src: `
import React from "react";

export const Identity = <T,>(x: T): T => x;

export function Panel({ title }: { title: string }) {
  return (
    <>
      <header className="hdr">{title}</header>
      <BalanceCard amount={42} />
    </>
  );
}
`,
		},
		{
			name: "js_async_template_regex_and_commonjs",
			lang: "js",
			src: `
const { add } = require("./math");

const svc = {
  async compute(items) {
    const pat = /item-[0-9]+/i;
    for (const it of items) {
      if (pat.test(it)) {
        await Promise.resolve(add(1, 2));
      }
    }
    return ` + "`count=${items.length}`" + `;
  },
};

module.exports = svc;
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := pool.ParseWith(context.Background(), tc.lang, []byte(tc.src), func(tree *Tree) error {
				root := tree.RootNode()
				if root == nil {
					t.Fatal("nil root node")
				}
				if root.Kind() != "program" {
					t.Fatalf("root kind = %q, want program", root.Kind())
				}
				if root.HasError() {
					t.Fatalf("unexpected syntax error for %s", tc.name)
				}
				if root.ChildCount() == 0 {
					t.Fatal("expected parsed top-level children")
				}
				return nil
			})
			if err != nil {
				t.Fatalf("ParseWith(%s): %v", tc.name, err)
			}
		})
	}
}

func TestPool_WithCSTBackendAndTimeout(t *testing.T) {
	customCalled := false
	backend := stubBackend{
		onParse: func() { customCalled = true },
	}
	pool := NewPool(PoolOptions{
		MaxParsersPerLang: 2,
		HeavyGateLimit:    1,
		LargeFileBytes:    DefaultLargeFileBytes,
		DefaultTimeout:    20 * time.Millisecond,
	}, WithCSTBackend(backend))
	defer pool.Close()

	tree, err := pool.Parse(context.Background(), "ts", []byte("export const a = 1;"))
	if err != nil {
		t.Fatalf("custom backend parse: %v", err)
	}
	tree.Close()
	if !customCalled {
		t.Fatal("expected custom CSTBackend to be invoked")
	}

	// Verify timeout wraps as ErrParseTimedOut when context expires inside backend.
	slowPool := NewPool(PoolOptions{
		DefaultTimeout: 15 * time.Millisecond,
		Backend:        slowBackend{delay: 100 * time.Millisecond},
	})
	defer slowPool.Close()

	_, err = slowPool.Parse(context.Background(), "ts", []byte("const x = 1;"))
	if !errors.Is(err, ErrParseTimedOut) {
		t.Fatalf("expected ErrParseTimedOut, got %v", err)
	}

	// Closed pool returns ErrPoolClosed.
	slowPool.Close()
	_, err = slowPool.Parse(context.Background(), "ts", []byte("const x = 1;"))
	if !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("expected ErrPoolClosed, got %v", err)
	}
}

type stubBackend struct {
	onParse func()
}

func (s stubBackend) Supports(lang string) bool {
	return normalizePoolGrammar(lang) == "ts"
}

func (s stubBackend) NewParser(string) (CSTParser, error) {
	return stubParser(s), nil
}

type stubParser struct {
	onParse func()
}

func (p stubParser) Parse(_ context.Context, src []byte) (*Tree, error) {
	if p.onParse != nil {
		p.onParse()
	}
	root := NewNode("program", true, false, 0, uint(len(src)), Point{}, Point{Column: uint(len(src))})
	return NewTree(root, nil), nil
}

func (stubParser) Reset() {}
func (stubParser) Close() {}

type slowBackend struct {
	delay time.Duration
}

func (slowBackend) Supports(lang string) bool {
	return strings.EqualFold(lang, "ts")
}

func (b slowBackend) NewParser(string) (CSTParser, error) {
	return slowParser(b), nil
}

type slowParser struct {
	delay time.Duration
}

func (p slowParser) Parse(ctx context.Context, _ []byte) (*Tree, error) {
	select {
	case <-time.After(p.delay):
		return NewTree(NewNode("program", true, false, 0, 0, Point{}, Point{}), nil), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (slowParser) Reset() {}
func (slowParser) Close() {}
