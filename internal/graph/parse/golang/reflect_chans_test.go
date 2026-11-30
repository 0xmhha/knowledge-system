package golang_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	gop "github.com/0xmhha/knowledge-system/internal/graph/parse/golang"
	"github.com/0xmhha/knowledge-system/pkg/graph/types"
)

// reflectFixtureEdges builds testdata/concurrency with opts and returns
// the edges that touch reflect_chans.go, each as "src type dst kind" (a
// trigger's kind cut to its channel line and mark).
func reflectFixtureEdges(t *testing.T, opts gop.LoadOptions) map[string]bool {
	t.Helper()
	g, err := gop.LoadAndResolveWith("testdata/concurrency", opts)
	if err != nil {
		t.Fatalf("LoadAndResolveWith: %v", err)
	}
	label := func(n types.Node) string {
		switch n.Type {
		case types.NodeCallSite, types.NodeChannel:
			return fmt.Sprintf("%s:%d", n.Type, n.StartLine)
		}
		return strings.TrimPrefix(n.QualifiedName, "mutex_fixture.")
	}
	byID := map[string]types.Node{}
	for _, n := range g.Nodes {
		byID[n.ID] = n
	}
	got := map[string]bool{}
	for _, e := range g.Edges {
		src, dst := byID[e.Src], byID[e.Dst]
		if !strings.HasSuffix(src.FilePath, "reflect_chans.go") && !strings.HasSuffix(dst.FilePath, "reflect_chans.go") {
			continue
		}
		kind := e.DispatchKind
		if i := strings.LastIndex(kind, ":"); e.Type == types.EdgeTriggers && i >= 0 {
			kind = kind[i:]
		}
		got[fmt.Sprintf("%s %s %s %s", label(src), e.Type, label(dst), kind)] = true
	}
	return got
}

// logEdges lists got when t failed.
func logEdges(t *testing.T, got map[string]bool) {
	t.Helper()
	if !t.Failed() {
		return
	}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.Log(k)
	}
}

// TestReflectChannelsAndHeldPrimitives checks, on
// testdata/concurrency/reflect_chans.go with the reflection links on
// (ckg build --reflect-links): a channel subscribed to a feed that
// delivers by reflect.Select gets a send from the feed's Send (and a
// trigger to its receive); a context's Done channel kept in a field makes
// the receive on the field a done_recv of that context; a cancel function
// kept in a field of type func() is a cancel when called through it; a
// channel received from a carrier inside a select is followed.
func TestReflectChannelsAndHeldPrimitives(t *testing.T) {
	got := reflectFixtureEdges(t, gop.LoadOptions{ReflectLinks: true})
	for _, want := range []string{
		"Channel:30 flows_to xferFeed.inbox reflect",
		"xferFeed.Send sends_to Channel:30 reflect",
		"xferFeed.Send triggers CallSite:32 :30",
		"CallSite:44 flows_to xferWatch.done sync",
		"CallSite:47 operates_on newXferWatch.ctx done_recv",
		"CallSite:49 operates_on xferWatch.cancel cancel",
		"xferPick triggers CallSite:65 :63~aliasing",
	} {
		if !got[want] {
			t.Errorf("missing %q", want)
		}
	}
	logEdges(t, got)
}

// TestReflectChannelsDefaultBuild: a default build records that the
// subscribed channel is held by the feed's field (flows_to of kind
// reflect) and links no send, receive or trigger through reflection: every
// feed of one type is one holder, so those links reach receives the send
// cannot. The other facts of the fixture stay.
func TestReflectChannelsDefaultBuild(t *testing.T) {
	got := reflectFixtureEdges(t, gop.LoadOptions{})
	if !got["Channel:30 flows_to xferFeed.inbox reflect"] {
		t.Error(`missing "Channel:30 flows_to xferFeed.inbox reflect"`)
	}
	for k := range got {
		if strings.HasSuffix(k, " "+types.DispatchReflect) && !strings.Contains(k, " flows_to ") {
			t.Errorf("default build links through reflection: %q", k)
		}
		if strings.HasPrefix(k, "xferFeed.") && strings.Contains(k, " triggers ") {
			t.Errorf("default build has a trigger from the feed: %q", k)
		}
	}
	for _, want := range []string{
		"CallSite:47 operates_on newXferWatch.ctx done_recv",
		"xferPick triggers CallSite:65 :63~aliasing",
	} {
		if !got[want] {
			t.Errorf("missing %q", want)
		}
	}
	logEdges(t, got)
}
