package main

import (
	"fmt"
	"net/url"
	"sync/atomic"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// cockpit is the controller's UI, which has a page for each session,
// workspace, command, node, memory, question and board message. Every such object a
// command prints carries its page's URL (cockpit_url), made here from the
// canonical origin the controller reports (Hotbed-Origin) when available, else
// the address the CLI called it at (#20754).
type cockpit struct {
	// base is "http://HOST:PORT" or "https://..."; empty when the command calls
	// no controller, and then nothing has a page.
	base string
	// override holds the canonical origin learned from the controller's
	// Hotbed-Origin response header (shared across shallow copies of cockpit/deps).
	override *atomic.Pointer[string]
}

func newCockpit(controllerAddr string) (cockpit, error) {
	base, err := api.ControllerBaseURL(controllerAddr)
	if err != nil {
		return cockpit{}, err
	}
	return cockpit{base: base, override: new(atomic.Pointer[string])}, nil
}

// setCanonicalBase records the controller's canonical public origin from
// Hotbed-Origin so subsequently formatted cockpit URLs use it instead of a
// legacy *.workers.dev address.
func (c cockpit) setCanonicalBase(origin string) {
	if c.override == nil || origin == "" {
		return
	}
	base, err := api.ControllerBaseURL(origin)
	if err != nil || base == "" {
		return
	}
	c.override.Store(&base)
}

func (c cockpit) origin() string {
	if c.override != nil {
		if p := c.override.Load(); p != nil && *p != "" {
			return *p
		}
	}
	return c.base
}

// home is the cockpit's front page.
func (c cockpit) home() string { return c.origin() + "/" }

func (c cockpit) session(id string) string   { return c.page("sessions", id) }
func (c cockpit) workspace(id string) string { return c.page("workspaces", id) }
func (c cockpit) command(id string) string   { return c.page("commands", id) }
func (c cockpit) node(hostname string) string {
	return c.page("nodes", hostname)
}

func (c cockpit) page(kind, id string) string {
	base := c.origin()
	if base == "" || id == "" {
		return ""
	}
	return base + "/" + kind + "/" + url.PathEscape(id)
}

// pages is, for each message that has a cockpit_url, the kind of page it
// has and the field that names it. They go by name, not Go type, for the
// messages of commands made from the API's descriptors at run time.
var pages = map[protoreflect.FullName]struct{ kind, key protoreflect.Name }{
	fullName(&pb.Session{}):          {"sessions", "id"},
	fullName(&pb.Workspace{}):        {"workspaces", "id"},
	fullName(&pb.SessionWorkspace{}): {"workspaces", "id"},
	fullName(&pb.Command{}):          {"commands", "id"},
	fullName(&pb.FinishedCommand{}):  {"commands", "id"},
	fullName(&pb.Node{}):             {"nodes", "hostname"},
	fullName(&pb.Memory{}):           {"memories", "id"},
	fullName(&pb.Skill{}):            {"skills", "id"},
	fullName(&pb.PersistentAgent{}):  {"agents", "id"},
	fullName(&pb.BenchmarkRun{}):     {"benchmarks", "id"},
	fullName(&pb.BenchmarkSummary{}): {"benchmarks", "id"},
	fullName(&pb.Question{}):          {"questions", "id"},
	fullName(&pb.Review{}):            {"reviews", "id"},
	fullName(&pb.ReviewBatch{}):       {"reviews", "review_id"},
	fullName(&pb.ReviewWalkthrough{}): {"reviews", "review_id"},
	fullName(&pb.BoardMessage{}):      {"board", "id"},
}

func fullName(m proto.Message) protoreflect.FullName { return m.ProtoReflect().Descriptor().FullName() }

// pageOf is the page of a message that has a cockpit_url; ok is false for a
// message the cockpit has no page for.
func (c cockpit) pageOf(m protoreflect.Message) (page string, ok bool) {
	p, ok := pages[m.Descriptor().FullName()]
	if !ok {
		return "", false
	}
	fd := m.Descriptor().Fields().ByName(p.key)
	v := m.Get(fd)
	var key string
	switch fd.Kind() {
	case protoreflect.Int32Kind, protoreflect.Int64Kind:
		if n := v.Int(); n > 0 {
			key = fmt.Sprint(n)
		}
	default:
		key = v.String()
	}
	return c.page(string(p.kind), key), true
}

// fill sets cockpit_url on every message in data that has one, when data is
// a protobuf message; other data makes its own URLs.
func (c cockpit) fill(data any) {
	if m, ok := data.(proto.Message); ok && c.origin() != "" {
		c.fillMessage(m.ProtoReflect())
	}
}

func (c cockpit) fillMessage(m protoreflect.Message) {
	if f := m.Descriptor().Fields().ByName("cockpit_url"); f != nil {
		page, ok := c.pageOf(m)
		if !ok {
			panic(fmt.Sprintf("%s has a cockpit_url but cockpit.pageOf gives it no page", m.Descriptor().FullName()))
		}
		if page != "" {
			m.Set(f, protoreflect.ValueOfString(page))
		}
	}
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case f.IsMap():
			if f.MapValue().Message() != nil {
				v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
					c.fillMessage(mv.Message())
					return true
				})
			}
		case f.IsList():
			if f.Message() != nil {
				for i, l := 0, v.List(); i < l.Len(); i++ {
					c.fillMessage(l.Get(i).Message())
				}
			}
		case f.Message() != nil:
			c.fillMessage(v.Message())
		}
		return true
	})
}
