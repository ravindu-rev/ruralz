// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
)

// TestVersionOf checks how versions compare: by number, a part that is
// missing as 0, and nothing but a number at the start as below every floor.
func TestVersionOf(t *testing.T) {
	for in, want := range map[string]int{
		"8.4.6": minRedis, "9.0.1": minValkey, "1.2.0": minValkeySearch, "8.10.3": 8<<16 | 10<<8 | 3,
		"8.4": 8<<16 | 4<<8, "8": 8 << 16, "8.4.6.9": minRedis, "8.4.6-rc1": minRedis, "8.4rc.6": 8<<16 | 4<<8,
		"8..6": 8 << 16, "300.1.2": 255<<16 | 1<<8 | 2, "": 0, "v8.4.6": 0, "unstable": 0, "-8.4.6": 0,
	} {
		if got := versionOf(in); got != want {
			t.Errorf("versionOf(%q) = %#x, want %#x", in, got, want)
		}
	}
}

// answers is a scripted server for identify: a reply text, or an error, for
// the first word or the first two of a command.
type answers map[string]any

// asker returns an asker over a that notes the commands it is sent.
func (a answers) asker(sent *[]string) asker {
	return func(args ...string) (string, error) {
		name := strings.Join(args[:min(2, len(args))], " ")
		*sent = append(*sent, name)
		reply, ok := a[name]
		if !ok {
			reply, ok = a[args[0]]
		}
		if !ok {
			return "", &replyError{msg: "unknown command '" + args[0] + "', with args beginning with: "}
		}
		if err, failed := reply.(error); failed {
			return "", err
		}
		text, _ := reply.(string)
		return text, nil
	}
}

// TestIdentify checks what makes a server one that the Semantic Cache uses:
// its own version, the version of its search module, and that this user may
// run the command of a lookup, never its name alone.
func TestIdentify(t *testing.T) {
	refused := func(msg string) error { return &replyError{msg: msg} }
	noPerm := func(cmd string) error {
		return refused("NOPERM User ruralz has no permissions to run the '" + cmd + "' command")
	}
	loading := refused(loadingReply)
	redis := func(version string) string {
		return "# Server\r\nredis_version:" + version + "\r\nredis_mode:standalone\r\nrun_id:abc\r\nserver_time_usec:1790000000123456\r\n"
	}
	valkey := func(version string) string {
		return "# Server\r\nredis_version:7.2.4\r\nserver_name:valkey\r\nvalkey_version:" + version + "\r\nrun_id:abc\r\n"
	}
	module := func(name, version string) string {
		return "# Modules\r\nmodule:name=json,ver=99999,api=1,filters=0,usedby=[],using=[],options=[]\r\n" +
			"module:name=" + name + ",ver=" + version + ",api=1,filters=0,usedby=[],using=[],options=[]\r\n"
	}
	noIndex := refused("Index with name 'rz:sc:probe' not found in database 0")
	for _, tc := range []struct {
		name  string
		a     answers
		want  engine
		fails bool
		probe string // the last command, when it matters
	}{
		{"Redis at its floor", answers{"INFO server": redis("8.4.6"), "VSIM": ""}, engineVectorSets, false, "VSIM rz:sc:probe"},
		{"Redis above its floor", answers{"INFO server": redis("8.10.3"), "VSIM": ""}, engineVectorSets, false, ""},
		{"Redis below its floor", answers{"INFO server": redis("8.4.5"), "VSIM": ""}, engineNone, false, "INFO server"},
		{"Redis 7", answers{"INFO server": redis("7.4.0")}, engineNone, false, "INFO server"},
		{"Redis without the command", answers{"INFO server": redis("8.4.6")}, engineNone, false, ""},
		{"Redis that does not let this user search", answers{"INFO server": redis("8.4.6"), "VSIM": noPerm("VSIM")}, engineNone, false, ""},
		{"Redis whose slot is elsewhere", answers{"INFO server": redis("8.4.6"), "VSIM": refused("MOVED 1 10.0.0.1:6379")}, engineVectorSets, false, ""},
		{"Redis that loads its data", answers{"INFO server": redis("8.4.6"), "VSIM": loading}, engineVectorSets, false, ""},
		{"Redis that hangs up on the search", answers{"INFO server": redis("8.4.6"), "VSIM": io.ErrUnexpectedEOF}, engineUnknown, true, ""},
		{"Redis with its own module named search", answers{"INFO server": redis("8.4.6"), "INFO modules": module("search", "81001"), "VSIM": ""}, engineVectorSets, false, "VSIM rz:sc:probe"},
		{"Redis that hides its version", answers{"INFO server": "# Server\r\nrun_id:abc\r\n", "VSIM": ""}, engineNone, false, "INFO server"},

		{"Valkey at both floors", answers{"INFO server": valkey("9.0.1"), "INFO modules": module("search", "66048"), "FT.SEARCH": noIndex}, engineSearch, false, "FT.SEARCH rz:sc:probe"},
		{"Valkey above both floors", answers{"INFO server": valkey("9.1.5"), "INFO modules": module("search", "66304"), "FT.SEARCH": noIndex}, engineSearch, false, ""},
		{"Valkey below its floor", answers{"INFO server": valkey("9.0.0"), "INFO modules": module("search", "66048"), "FT.SEARCH": noIndex}, engineNone, false, "INFO server"},
		{"Valkey with an old module", answers{"INFO server": valkey("9.0.9"), "INFO modules": module("search", "10003"), "FT.SEARCH": noIndex}, engineNone, false, "INFO modules"},
		{"Valkey with the module just below", answers{"INFO server": valkey("9.0.1"), "INFO modules": module("search", "66047"), "FT.SEARCH": noIndex}, engineNone, false, "INFO modules"},
		{"Valkey without the module", answers{"INFO server": valkey("9.0.7"), "INFO modules": "# Modules\r\n"}, engineNone, false, ""},
		{"Valkey with a module of another name", answers{"INFO server": valkey("9.0.7"), "INFO modules": module("searchlight", "66304")}, engineNone, false, ""},
		{"Valkey that does not let this user search", answers{"INFO server": valkey("9.0.1"), "INFO modules": module("search", "66048"), "FT.SEARCH": noPerm("FT.SEARCH")}, engineNone, false, ""},
		{"Valkey that does not name its modules", answers{"INFO server": valkey("9.0.1"), "INFO modules": noPerm("info")}, engineNone, false, ""},
		{"Valkey that loads while it names them", answers{"INFO server": valkey("9.0.1"), "INFO modules": loading}, engineUnknown, false, ""},
		{"Valkey that hangs up on the modules", answers{"INFO server": valkey("9.0.1"), "INFO modules": io.EOF}, engineUnknown, true, ""},
		{"Valkey that hangs up on the search", answers{"INFO server": valkey("9.0.1"), "INFO modules": module("search", "66048"), "FT.SEARCH": io.EOF}, engineUnknown, true, ""},

		{"Dragonfly", answers{"INFO server": "redis_version:7.4.0\r\ndragonfly_version:df-v2.0.2\r\n", "FT.SEARCH": noIndex}, engineNone, false, "INFO server"},
		{"Dragonfly that claims a newer Redis", answers{"INFO server": "redis_version:9.0.0\r\ndragonfly_version:df-v9.9.9\r\n", "VSIM": ""}, engineNone, false, "INFO server"},

		{"INFO refused to this user", answers{"INFO server": noPerm("info"), "VSIM": ""}, engineNone, false, "INFO server"},
		{"no INFO", answers{"VSIM": ""}, engineNone, false, "INFO server"},
		{"INFO while loading", answers{"INFO server": loading}, engineUnknown, false, "INFO server"},
		{"a connection that fails", answers{"INFO server": io.EOF}, engineUnknown, true, "INFO server"},
	} {
		var sent []string
		id, err := identify(tc.a.asker(&sent))
		if id.engine != tc.want || (err != nil) != tc.fails {
			t.Errorf("%s: engine %d, %v; want %d, an error: %v", tc.name, id.engine, err, tc.want, tc.fails)
		}
		if tc.probe != "" && sent[len(sent)-1] != tc.probe {
			t.Errorf("%s: asked %q, want %q last", tc.name, sent, tc.probe)
		}
	}

	var sent []string
	id, err := identify(answers{"INFO server": redis("8.4.6"), "VSIM": ""}.asker(&sent))
	if err != nil || id.run != "abc" || id.ms != 1790000000123 {
		t.Errorf("run_id %q and time %d, %v; want what INFO says", id.run, id.ms, err)
	}
}

// TestSupportsVectorSearch checks what Supports and Status say of a driver
// that uses a Semantic Cache, on each engine and on a server of neither, and
// what the log says of it once.
func TestSupportsVectorSearch(t *testing.T) {
	v := statestoretest.Embedding("v", 8)
	for _, tc := range []struct {
		name         string
		id           fakeIdentity
		sets, search bool
		verdict      statestore.Tristate
		log          string
	}{
		{"vector sets", vectorSets(), true, false, statestore.Yes, "state store holds the Semantic Cache in Vector Sets"},
		{"valkey-search", valkeySearch(), false, true, statestore.Yes, "state store holds the Semantic Cache in valkey-search indexes"},
		{"Redis below its floor", redisIdentity("8.4.5"), false, false, statestore.No, noVectorSearch},
		{"Valkey with an old module", valkeyIdentity("9.0.9", 10003), false, false, statestore.No, noVectorSearch},
		{"Dragonfly", dragonflyIdentity(), false, false, statestore.No, noVectorSearch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: tc.id}})
			f.ready()
			if f.d.Status().SemanticSearch != statestore.Unknown || f.d.Supports(statestore.CapVectorSets) || f.d.Supports(statestore.CapValkeySearch) {
				t.Fatal("a driver whose snapshots use no Semantic Cache says something of vector search")
			}
			s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("a", 8)}}
			f.d.SetSemantic(useOf(s.key.Index))
			c := s.lookup(v, 0.5)
			f.read(c)
			w := s.store(v, "x")
			f.write(w)
			if tc.verdict == statestore.Yes {
				if c.Err != nil || w.Err != nil {
					t.Fatalf("lookup %v, store %v", c.Err, w.Err)
				}
			} else if c.Err != statestore.ErrUnsupported || w.Err != statestore.ErrUnsupported || c.Done || w.Applied {
				t.Fatalf("lookup %v, store %v; want RZ-STS-005", c.Err, w.Err)
			}
			if got := f.d.Status().SemanticSearch; got != tc.verdict {
				t.Errorf("Status: vector search %v, want %v", got, tc.verdict)
			}
			if f.d.Supports(statestore.CapVectorSets) != tc.sets || f.d.Supports(statestore.CapValkeySearch) != tc.search {
				t.Errorf("Supports: Vector Sets %v, valkey-search %v", f.d.Supports(statestore.CapVectorSets), f.d.Supports(statestore.CapValkeySearch))
			}
			waitFor(t, "the log line", func() bool { return f.logs.count(tc.log) > 0 })
			for range 2 * int(recheckEvery/time.Second) {
				f.step(time.Second)
			}
			if n := f.logs.count(tc.log); n != 1 {
				t.Errorf("%q logged %d times, want once:\n%s", tc.log, n, f.logs.text())
			}
		})
	}
}

// noVectorSearch is what the log says of a server without vector search.
const noVectorSearch = "state store offers no vector search; Semantic Cache calls fail with RZ-STS-005"

// TestFailoverChangesEngine: an endpoint that moves to a server without
// vector search answers with RZ-STS-005 from its first new connection on,
// and is used again once it is back at one that has it.
func TestFailoverChangesEngine(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
		v := statestoretest.Embedding("v", 8)
		f.keep(v, "x")
		// wants looks up, while time passes, until the answer is err.
		wants := func(what string, err *statestore.Error) {
			t.Helper()
			f.moving(what, func() bool {
				c := f.lookup(v, 0.5)
				c.Timeout = time.Minute
				f.read(c)
				return c.Err == err
			})
		}
		f.srv.setIdentity(redisIdentity("7.4.0"))
		wants("RZ-STS-005 of the server without vector search", statestore.ErrUnsupported)
		if got := f.d.Status().SemanticSearch; got != statestore.No {
			t.Errorf("Status: vector search %v without it", got)
		}
		for range 5 {
			c := f.lookup(v, 0.5)
			f.read(c)
			if c.Err != statestore.ErrUnsupported {
				t.Fatalf("lookup %v, want RZ-STS-005 each time", c.Err)
			}
		}
		// The same server gains the module, or the user the permission,
		// without a new connection.
		f.srv.mu.Lock()
		f.srv.identity = id
		f.srv.mu.Unlock()
		wants("an answer of the server with vector search", nil)
		if got := f.d.Status().SemanticSearch; got != statestore.Yes {
			t.Errorf("Status: vector search %v with it", got)
		}
		if n := f.logs.count(noVectorSearch); n != 1 {
			t.Errorf("%q logged %d times, want once", noVectorSearch, n)
		}
	})
}

// TestFailoverToVectorSearch: an endpoint that moves from a server without
// vector search, to which nothing sends a call, to one that has it is used
// with the next passes after the connection to the first ended, long before a
// server without vector search is asked again.
func TestFailoverToVectorSearch(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: redisIdentity("7.4.0")}})
		f.ready()
		s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("a", 8)}}
		f.d.SetSemantic(useOf(s.key.Index))
		d := f.d.semantic.Load()
		offers := func(want statestore.Tristate) bool { return f.d.Status().SemanticSearch == want }
		waitFor(t, "the server without vector search", func() bool { return offers(statestore.No) })
		f.srv.setIdentity(id)
		waitFor(t, "the connection to it to end", func() bool { return d.conns.len() == 0 || offers(statestore.Yes) })
		f.steps("the next server says what it is", func() bool { return offers(statestore.Yes) }, MaintenanceTick, recheckEvery/2)
		s.keep(statestoretest.Embedding("v", 8), "x")
	})
}

// TestEngineAskedAgain: a server that did not say what it is, as one that
// loads its data, is asked again, and no lookup fails with RZ-STS-005 for it.
func TestEngineAskedAgain(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newFixture(t, fixtureOptions{
			fake: fakeOptions{identity: id},
			setup: func(s *fakeServer) {
				s.inject(&fault{cmd: "INFO", err: loadingReply})
			},
			// The clock moves during the lookups below: a lane waits longer than any of them.
			limits: statestore.Limits{SemanticTimeout: time.Hour},
		})
		f.ready()
		s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("a", 8)}}
		f.d.SetSemantic(useOf(s.key.Index))
		v := statestoretest.Embedding("v", 8)
		waitFor(t, "a server that says nothing", func() bool { return f.srv.count("INFO") > 1 })
		if got := f.d.Status().SemanticSearch; got != statestore.Unknown {
			t.Fatalf("Status: vector search %v of a server that says nothing", got)
		}
		f.srv.clearFaults()
		f.moving("an answer once the server says what it is", func() bool {
			c := s.lookup(v, 0.5)
			c.Timeout = time.Minute
			f.read(c)
			if c.Err != nil && !errors.Is(c.Err, statestore.ErrTimeout) {
				t.Fatalf("lookup %v while the server is not known", c.Err)
			}
			return c.Err == nil
		})
	})
}

// TestClusterSupportsOnceAllTold: a primary that did not say what it is leaves
// the lookups of the others answered, and the deployment one whose vector
// search is not known.
func TestClusterSupportsOnceAllTold(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: id}, cluster: 3})
		f.ready()
		silent := f.nodes[2]
		silent.inject(&fault{cmd: "INFO", err: loadingReply})
		s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("a", 8)}}
		f.d.SetSemantic(useOf(s.key.Index))
		for i := range 2 {
			s.semanticOn(i).keep(statestoretest.Embedding("v", 8), "x")
		}
		offered := func() bool {
			return f.d.Supports(statestore.CapVectorSets) || f.d.Supports(statestore.CapValkeySearch)
		}
		if got := f.d.Status().SemanticSearch; got != statestore.Unknown || offered() {
			t.Errorf("a primary says nothing: Status %v, Supports %v; want neither yes nor no", got, offered())
		}
		silent.clearFaults()
		f.steps("vector search on every primary", offered, MaintenanceTick, recheckEvery/2)
		if got := f.d.Status().SemanticSearch; got != statestore.Yes {
			t.Errorf("Status: vector search %v once every primary told", got)
		}
	})
}

// TestInfoCommands checks what the vector client asks a new server for, and
// that nothing of it reaches the connections of the State client.
func TestInfoCommands(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
	f.ready()
	f.awaitIdle()
	before := f.srv.commands()
	if slices.Contains(before, "VSIM") || slices.Contains(before, "FT.SEARCH") {
		t.Fatalf("a State client without a Semantic Cache sent %q", before)
	}
}
