// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestRulesOf checks the rules that a config sets, and those it leaves out.
func TestRulesOf(t *testing.T) {
	t.Parallel()
	yes, no, depth := true, false, int32(3)
	trusted := trustedOf(t, "{a}")
	limits, session := DefaultLimits(), Session{Operations: 20, PerSecond: 10, KeepAlive: 15 * time.Second}
	limits.MaxDepth = 3
	for _, tt := range []struct {
		name    string
		config  *v1alpha1.ValidationGraphQLConfig
		trusted *Trusted
		want    Rules
	}{
		{"none", nil, nil, Rules{Limits: DefaultLimits(), Automatic: true, Session: session}},
		{"empty", &v1alpha1.ValidationGraphQLConfig{}, nil, Rules{Limits: DefaultLimits(), Automatic: true, Session: session}},
		{"automatic", &v1alpha1.ValidationGraphQLConfig{AutomaticPersistedQueries: &yes}, nil, Rules{Limits: DefaultLimits(), Automatic: true, Session: session}},
		{"a limit, automatic off", &v1alpha1.ValidationGraphQLConfig{MaxDepth: &depth, AutomaticPersistedQueries: &no}, nil, Rules{Limits: limits, Session: session}},
		{"trusted", &v1alpha1.ValidationGraphQLConfig{}, trusted, Rules{Limits: DefaultLimits(), Automatic: true, Trusted: trusted, Session: session}},
		{
			"a bound of a session", &v1alpha1.ValidationGraphQLConfig{MaxSessionOperations: &depth}, nil,
			Rules{Limits: DefaultLimits(), Automatic: true, Session: Session{Operations: 3, PerSecond: 10, KeepAlive: 15 * time.Second}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := RulesOf(tt.config, tt.trusted); got != tt.want {
				t.Errorf("RulesOf = %+v, want %+v", got, tt.want)
			}
		})
	}
	if got := DefaultRules(); got != RulesOf(nil, nil) {
		t.Errorf("DefaultRules = %+v", got)
	}
}

// admit is Admit, Check for each of rules, and Settle.
func admit(ctx context.Context, r *Request, docs Documents, store Store, rules ...Rules) (*Admission, error) {
	a, err := Admit(ctx, r, docs)
	if err != nil {
		return nil, err
	}
	for _, rs := range rules {
		if err := a.Check(rs); err != nil {
			return nil, err
		}
	}
	return a, a.Settle(ctx, store)
}

// TestAdmittedDocuments checks which document runs for each form of a request
// under each set of rules.
func TestAdmittedDocuments(t *testing.T) {
	t.Parallel()
	const known, other = "{a}", "{b}"
	automatic := DefaultRules()
	off := Rules{Limits: DefaultLimits()}
	trusted := Rules{Limits: DefaultLimits(), Automatic: true, Trusted: trustedOf(t, known)}
	trustedOff := Rules{Limits: DefaultLimits(), Trusted: trusted.Trusted}
	both := Rules{Limits: DefaultLimits(), Trusted: trustedOf(t, known, other)}
	docs := AnyOf{cacheOf(t, known, other), trusted.Trusted}
	tests := []struct {
		name  string
		rules []Rules
		r     Request
		want  string // the operation that runs, or empty
		code  string
		text  string
	}{
		{"a document", []Rules{automatic}, Request{Query: other}, "query{b}", "", ""},
		{"a document with its hash", []Rules{automatic}, Request{Query: other, Hash: Hash(other)}, "query{b}", "", ""},
		{"a document with the hash of another", []Rules{automatic}, Request{Query: other, Hash: Hash(known)}, "", CodeRefused, "names by its hash"},
		{"a known hash", []Rules{automatic}, Request{Hash: Hash(known)}, "query{a}", "", ""},
		{"an unknown hash", []Rules{automatic}, Request{Hash: Hash("{c}")}, "", CodeQueryNotFound, "PersistedQueryNotFound"},
		{"neither", []Rules{automatic}, Request{}, "", CodeRefused, "neither a document nor the hash"},
		{"no Policy: a document", nil, Request{Query: other}, "query{b}", "", ""},
		{"no Policy: a known hash", nil, Request{Hash: Hash(known)}, "query{a}", "", ""},

		{"off: a document", []Rules{off}, Request{Query: other}, "query{b}", "", ""},
		{"off: a document with its hash", []Rules{off}, Request{Query: other, Hash: Hash(other)}, "query{b}", "", ""},
		{"off: a document with the hash of another", []Rules{off}, Request{Query: other, Hash: Hash(known)}, "", CodeRefused, "names by its hash"},
		{"off: a known hash", []Rules{off}, Request{Hash: Hash(known)}, "", CodeQueryNotSupported, "PersistedQueryNotSupported"},
		{"off: neither", []Rules{off}, Request{}, "", CodeRefused, "neither a document nor the hash"},
		{"off for one of two: a known hash", []Rules{automatic, off}, Request{Hash: Hash(known)}, "", CodeQueryNotSupported, "PersistedQueryNotSupported"},

		{"trusted: its hash", []Rules{trusted}, Request{Hash: Hash(known)}, "query{a}", "", ""},
		{"trusted: its text", []Rules{trusted}, Request{Query: known}, "query{a}", "", ""},
		{"trusted: both", []Rules{trusted}, Request{Query: known, Hash: Hash(known)}, "query{a}", "", ""},
		{"trusted: its text with another hash", []Rules{trusted}, Request{Query: known, Hash: Hash(other)}, "", CodeRefused, "names by its hash"},
		{"trusted: another text", []Rules{trusted}, Request{Query: other}, "", CodeRefused, "none of the trusted documents"},
		{"trusted: another text with its hash", []Rules{trusted}, Request{Query: other, Hash: Hash(other)}, "", CodeRefused, "none of the trusted documents"},
		{"trusted: its text with one more space", []Rules{trusted}, Request{Query: known + " "}, "", CodeRefused, "none of the trusted documents"},
		{"trusted: a hash the Node knows", []Rules{trusted}, Request{Hash: Hash(other)}, "", CodeRefused, "none of the trusted documents"},
		{"trusted, automatic off: its hash", []Rules{trustedOff}, Request{Hash: Hash(known)}, "query{a}", "", ""},
		{"two sets of trusted documents: in both", []Rules{both, trusted}, Request{Query: known}, "query{a}", "", ""},
		{"two sets of trusted documents: in one", []Rules{both, trusted}, Request{Query: other}, "", CodeRefused, "none of the trusted documents"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a, err := admit(t.Context(), &tt.r, docs, nil, tt.rules...)
			if tt.code != "" {
				if err == nil {
					t.Fatalf("%q runs, want %s", a.text, tt.code)
				}
				wantRefusal(t, err, tt.code, tt.text)
				return
			}
			if err != nil {
				t.Fatalf("the request is refused: %v", err)
			}
			if a.text != tt.want {
				t.Errorf("%q runs, want %q", a.text, tt.want)
			}
		})
	}
}

// TestUnknown checks what a client is told whose hash is not known: that its
// Route takes no such request, or runs other documents, before that it should
// send the document.
func TestUnknown(t *testing.T) {
	t.Parallel()
	automatic, off := DefaultRules(), Rules{Limits: DefaultLimits()}
	trusted := Rules{Automatic: true, Trusted: trustedOf(t, "{a}")}
	for _, tt := range []struct {
		name  string
		rules []Rules
		code  string
		text  string
	}{
		{"no Policy", nil, CodeQueryNotFound, messageQueryNotFound},
		{"automatic", []Rules{automatic, automatic}, CodeQueryNotFound, messageQueryNotFound},
		{"off", []Rules{off, automatic}, CodeQueryNotSupported, messageQueryNotSupported},
		{"off for one of two", []Rules{automatic, off}, CodeQueryNotSupported, messageQueryNotSupported},
		{"trusted", []Rules{trusted}, CodeRefused, "none of the trusted documents"},
		{"trusted beside off", []Rules{off, trusted, automatic}, CodeRefused, "none of the trusted documents"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			wantRefusal(t, Unknown(tt.rules...), tt.code, tt.text)
		})
	}
}

// TestAdmitWithoutTheStore checks that a store that fails makes a client send
// its document again, that the failure is not lost, and that a request runs
// whose document does not register.
func TestAdmitWithoutTheStore(t *testing.T) {
	t.Parallel()
	down := errors.New("no connection")
	store := failingStore{down}
	_, err := Admit(t.Context(), &Request{Hash: hashA}, store)
	wantRefusal(t, err, CodeQueryNotFound, "PersistedQueryNotFound")
	if !errors.Is(err, down) {
		t.Errorf("the error %v does not lead to the store's", err)
	}
	if _, err := Admit(t.Context(), &Request{Hash: hashA}, nil); err == nil {
		t.Error("a hash finds a document where there is none")
	} else {
		wantRefusal(t, err, CodeQueryNotFound, "PersistedQueryNotFound")
	}
	for name, s := range map[string]Store{"a store that fails": store, "no store": nil} {
		if a, err := admit(t.Context(), &Request{Query: "{a}", Hash: hashA}, nil, s); err != nil || a.text != "query{a}" {
			t.Errorf("%s: the document with its hash gives %v, %v", name, a, err)
		}
	}
}

// TestCheckHoldsEachPolicy checks that an operation has to pass every Policy
// that applies, and the default limits when none does.
func TestCheckHoldsEachPolicy(t *testing.T) {
	t.Parallel()
	limit := func(set func(*Limits)) Rules {
		rs := DefaultRules()
		set(&rs.Limits)
		return rs
	}
	deep := "{a" + strings.Repeat("{a", 12) + strings.Repeat("}", 13)
	wide := func(n int) string { return "{" + strings.Repeat("a ", n) + "}" }
	loose := limit(func(l *Limits) { l.MaxDepth, l.MaxFields = 20, 2000 })
	for _, tt := range []struct {
		name     string
		document string
		rules    []Rules
		limit    string
	}{
		{"the default depth", deep, nil, fieldDepth},
		{"the default fields", wide(1001), nil, fieldFields},
		{"at the default fields", wide(1000), nil, ""},
		{"a Policy that allows more depth", deep, []Rules{loose}, ""},
		{"a Policy that allows more fields", wide(2000), []Rules{loose}, ""},
		{"past a Policy that allows more fields", wide(2001), []Rules{loose}, fieldFields},
		{"a second Policy that allows less", deep, []Rules{loose, DefaultRules()}, fieldDepth},
		{"a first Policy that allows less", deep, []Rules{DefaultRules(), loose}, fieldDepth},
		{"a Policy without introspection", "{__schema{types{name}}}", []Rules{limit(func(l *Limits) { l.Introspection = false })}, fieldIntrospection},
		{"introspection by default", "{__schema{types{name}}}", nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := admit(t.Context(), &Request{Query: tt.document}, nil, nil, tt.rules...)
			var e *Error
			switch {
			case tt.limit == "":
				if err != nil {
					t.Errorf("the operation is refused: %v", err)
				}
			case !errors.As(err, &e) || e.Code != CodeRefused || e.Limit != tt.limit:
				t.Errorf("the operation gives %v, want a refusal by %s", err, tt.limit)
			}
		})
	}
}

// TestRegister checks which documents a request registers.
func TestRegister(t *testing.T) {
	t.Parallel()
	long := func(n int) string { return "{a}" + strings.Repeat(" ", n-3) }
	automatic, off := DefaultRules(), Rules{Limits: DefaultLimits()}
	trusts := func(document string) Rules {
		return Rules{Limits: DefaultLimits(), Automatic: true, Trusted: trustedOf(t, document)}
	}
	tests := []struct {
		name       string
		rules      []Rules
		document   string
		hash       bool
		registered bool
	}{
		{"a document with its hash", []Rules{automatic}, "{a}", true, true},
		{"a document with its hash where no Policy applies", nil, "{a}", true, true},
		{"a document alone", []Rules{automatic}, "{a}", false, false},
		{"a document of 64 KiB", []Rules{automatic}, long(64 << 10), true, true},
		{"a document of 64 KiB and a byte", []Rules{automatic}, long(64<<10 + 1), true, false},
		{"without automatic persisted queries", []Rules{off}, "{a}", true, false},
		{"without them in one of two Policies", []Rules{automatic, off}, "{a}", true, false},
		{"with trusted documents", []Rules{trusts("{a}")}, "{a}", true, false},
		{"with trusted documents in one of two Policies", []Rules{trusts("{a}"), automatic}, "{a}", true, false},
		{"with trusted documents, without its hash", []Rules{trusts("{a}")}, "{a}", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := cacheOf(t)
			r := &Request{Query: tt.document}
			if tt.hash {
				r.Hash = Hash(tt.document)
			}
			if _, err := admit(t.Context(), r, store, store, tt.rules...); err != nil {
				t.Fatalf("the request is refused: %v", err)
			}
			d, ok, _ := store.Document(t.Context(), Hash(tt.document))
			if ok != tt.registered || ok && d != tt.document {
				t.Errorf("the store holds the document: %t, want %t", ok, tt.registered)
			}
		})
	}
}

// TestRefusedRegistersNothing checks that a document whose operation is
// refused, by a Policy or by the default limits, stays unknown.
func TestRefusedRegistersNothing(t *testing.T) {
	t.Parallel()
	narrow := DefaultRules()
	narrow.Limits.MaxFields = 1
	wide := "{" + strings.Repeat("a ", 1001) + "}"
	for name, tt := range map[string]struct {
		document string
		rules    []Rules
	}{
		"by a Policy": {"{a b}", []Rules{narrow}},
		"by default":  {wide, nil},
	} {
		store := cacheOf(t)
		if _, err := admit(t.Context(), &Request{Query: tt.document, Hash: Hash(tt.document)}, store, store, tt.rules...); err == nil {
			t.Fatalf("%s: the operation runs", name)
		}
		if n := store.Bytes(); n != 0 {
			t.Errorf("%s: the refused document registered, %d bytes", name, n)
		}
	}
}

// countingStore counts the registrations.
type countingStore struct {
	*Cache
	n int
}

// Register counts and keeps document.
func (s *countingStore) Register(ctx context.Context, hash, document string) error {
	s.n++
	return s.Cache.Register(ctx, hash, document)
}

// TestRegisteredOnce checks the whole flow of the protocol: a hash that is
// not known, the document with it, and the hash again, which registers
// nothing anew.
func TestRegisteredOnce(t *testing.T) {
	t.Parallel()
	store := &countingStore{Cache: NewCache(CacheBytes)}
	send := func(body string) (*Admission, error) {
		r, err := DecodeBody([]byte(body), nil)
		if err != nil {
			return nil, err
		}
		return admit(t.Context(), r, store, store)
	}
	_, err := send(`{` + hashOf("{a}") + `}`)
	wantRefusal(t, err, CodeQueryNotFound, "PersistedQueryNotFound")
	if _, err := send(`{"query":"{a}",` + hashOf("{a}") + `}`); err != nil {
		t.Fatalf("the document with its hash: %v", err)
	}
	a, err := send(`{` + hashOf("{a}") + `}`)
	if err != nil {
		t.Fatalf("the hash alone, once its document is known: %v", err)
	}
	if a.text != "query{a}" || store.n != 1 {
		t.Errorf("the hash runs %q after %d registrations, want query{a} after 1", a.text, store.n)
	}
}

// TestRegisterAtOnce checks that clients which register the same documents at
// the same time leave each of them there whole.
func TestRegisterAtOnce(t *testing.T) {
	t.Parallel()
	const documents, clients = 8, 8
	store := cacheOf(t)
	document := func(i int) string { return "{a" + strconv.Itoa(i) + "}" }
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			for i := range documents {
				r := &Request{Query: document(i), Hash: Hash(document(i))}
				if _, err := admit(t.Context(), r, store, store); err != nil {
					t.Errorf("the document %d is refused: %v", i, err)
				}
			}
		})
	}
	wg.Wait()
	for i := range documents {
		if a, err := Admit(t.Context(), &Request{Hash: Hash(document(i))}, store); err != nil || a.text != "query"+document(i) {
			t.Errorf("the hash of the document %d gives %v, %v", i, a, err)
		}
	}
	if got, want := store.Bytes(), cacheOf(t, func() (ds []string) {
		for i := range documents {
			ds = append(ds, document(i))
		}
		return ds
	}()...).Bytes(); got != want {
		t.Errorf("the documents take %d bytes, want the %d of one client's", got, want)
	}
}

// TestReread checks that what the Policies leave runs only when it passes what
// the client's operation did, and that a change of the values alone is no other
// operation.
func TestReread(t *testing.T) {
	t.Parallel()
	const document = "query Q($a: Int) { a(b: $a) }"
	narrow := DefaultRules()
	narrow.Limits.MaxFields = 1
	trusts := Rules{Limits: DefaultLimits(), Trusted: trustedOf(t, document, "query Q{b}")}
	tests := []struct {
		name  string
		rules []Rules
		get   bool
		body  string
		want  string // the request that goes on
		code  string
		text  string
	}{
		{"unchanged", nil, false, `{"query":"query Q($a:Int){a(b:$a)}","operationName":"Q"}`, `{"query":"query Q($a:Int){a(b:$a)}","operationName":"Q"}`, "", ""},
		{"other variables", []Rules{trusts}, false, `{"query":"query Q($a:Int){a(b:$a)}","variables":{ "a": 2 }}`, `{"query":"query Q($a:Int){a(b:$a)}","operationName":"Q","variables":{"a":2}}`, "", ""},
		{"other extensions", []Rules{trusts}, false, `{"query":"query Q($a:Int){a(b:$a)}","extensions":{"x":1}}`, `{"query":"query Q($a:Int){a(b:$a)}","operationName":"Q","extensions":{"x":1}}`, "", ""},
		{"the same operation in other words", []Rules{trusts}, false, `{"query":"query Q( $a: Int ) { a( b: $a ) } # x"}`, `{"query":"query Q($a:Int){a(b:$a)}","operationName":"Q"}`, "", ""},
		{"another operation within the limits", []Rules{narrow}, false, `{"query":"{b}"}`, `{"query":"query{b}"}`, "", ""},
		{"another operation past the limits", []Rules{narrow}, false, `{"query":"{b c}"}`, "", CodeRefused, "over the limit of 1"},
		{"another operation past the default limits", nil, false, `{"query":"{` + strings.Repeat("a ", 1001) + `}"}`, "", CodeRefused, "over the limit of 1000"},
		{"another trusted document", []Rules{trusts}, false, `{"query":"query Q{b}"}`, `{"query":"query Q{b}","operationName":"Q"}`, "", ""},
		{"a document that is not trusted", []Rules{trusts}, false, `{"query":"query Q{c}"}`, "", CodeRefused, "none of the trusted documents"},
		{"a mutation in a GET", nil, true, `{"query":"mutation{a}"}`, "", CodeRefused, "a GET runs no mutation"},
		{"a hash alone", nil, false, `{` + hashOf(document) + `}`, "", CodeRefused, "neither a document"},
		{"no request", nil, false, `[]`, "", CodeRefused, "is a list"},
		{"no JSON", nil, false, `{`, "", CodeNotJSON, "not strict JSON"},
		{"no body", nil, false, ``, "", CodeNotJSON, "not strict JSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := &Request{Query: document, get: tt.get}
			a, err := admit(t.Context(), r, nil, nil, tt.rules...)
			if err != nil {
				t.Fatalf("the client's operation is refused: %v", err)
			}
			o, err := a.Reread([]byte(tt.body), nil)
			if tt.code != "" {
				if err == nil {
					t.Fatalf("%q runs, want %s", o.Text(), tt.code)
				}
				wantRefusal(t, err, tt.code, tt.text)
				return
			}
			if err != nil {
				t.Fatalf("Reread: %v", err)
			}
			if got, _, err := o.Body(nil); err != nil || string(got) != tt.want {
				t.Errorf("Reread gives %s, %v, want %s", got, err, tt.want)
			}
		})
	}
}

// byVariables is a Schema that knows the field a alone, and prices an operation by
// the variable n of its request.
type byVariables struct {
	// asked are the operations and the limits that it was asked about.
	asked []string
}

// Check implements Schema.
func (s *byVariables) Check(o *Operation, l Limits) error {
	s.asked = append(s.asked, fmt.Sprintf("%s %s of %d", o.Text(), o.Variables(), l.MaxComplexity))
	if !strings.HasSuffix(o.Text(), "{a}") {
		return refuse("no such field")
	}
	var values struct{ N int }
	if o.Variables() != nil {
		if err := json.Unmarshal(o.Variables(), &values); err != nil {
			return err
		}
	}
	return l.CheckComplexity(o, values.N)
}

// TestSchema checks that a Route with a schema holds an operation to it for each
// Policy, after what needs none, and once more when a Policy has changed the
// variables alone, since these can change what it costs.
func TestSchema(t *testing.T) {
	t.Parallel()
	points := func(n int) Rules {
		rs := DefaultRules()
		rs.Limits.MaxComplexity, rs.Limits.MaxFields = n, 0
		return rs
	}
	trusts := points(9)
	trusts.Trusted = trustedOf(t, "{a}")
	flat := points(9)
	flat.Limits.MaxDepth = 0
	const cheap, dear = `{"n":3}`, `{"n":6}`
	for _, tt := range []struct {
		name      string
		document  string
		variables string
		rules     []Rules
		// reread is the body that the Policies leave, empty for the client's.
		reread string
		// asked is what the schema was asked, and text is in the refusal, empty
		// for none.
		asked []string
		text  string
	}{
		{"one Policy", "{a}", cheap, []Rules{points(3)}, "", []string{"query{a} " + cheap + " of 3"}, ""},
		{"no Policy", "{a}", cheap, nil, "", []string{"query{a} " + cheap + " of 5000"}, ""},
		{"two Policies", "{a}", cheap, []Rules{points(5), points(4)}, "", []string{"query{a} " + cheap + " of 5", "query{a} " + cheap + " of 4"}, ""},
		{"past the second", "{a}", cheap, []Rules{points(5), points(2)}, "", []string{"query{a} " + cheap + " of 5", "query{a} " + cheap + " of 2"}, "over the limit of 2"},
		{"no such field", "{b}", "", []Rules{points(5)}, "", []string{"query{b}  of 5"}, "no such field"},
		{"no such field in a document that is not trusted", "{b}", "", []Rules{trusts}, "", nil, "none of the trusted documents"},
		{"no such field past a limit that needs no schema", "{b}", "", []Rules{flat}, "", nil, "over the limit of 0"},
		{"other variables", "{a}", cheap, []Rules{trusts, points(6)}, `{"query":"query{a}","variables":` + dear + `}`, []string{
			"query{a} " + cheap + " of 9", "query{a} " + cheap + " of 6", "query{a} " + dear + " of 9", "query{a} " + dear + " of 6",
		}, ""},
		{"other variables past a limit", "{a}", cheap, []Rules{points(5)}, `{"query":"query{a}","variables":` + dear + `}`, []string{
			"query{a} " + cheap + " of 5", "query{a} " + dear + " of 5",
		}, "over the limit of 5"},
		{"another operation", "{a}", cheap, []Rules{points(5)}, `{"query":"mutation{a}"}`, []string{"query{a} " + cheap + " of 5", "mutation{a}  of 5"}, ""},
		{"another operation that has no such field", "{a}", cheap, []Rules{points(5)}, `{"query":"{b}"}`, []string{"query{a} " + cheap + " of 5", "query{b}  of 5"}, "no such field"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := &Request{Query: tt.document}
			if tt.variables != "" {
				r.Variables = []byte(tt.variables)
			}
			a, err := Admit(t.Context(), r, nil)
			if err != nil {
				t.Fatal(err)
			}
			s := &byVariables{}
			a.By(s)
			for i := 0; err == nil && i < len(tt.rules); i++ {
				err = a.Check(tt.rules[i])
			}
			if err == nil {
				err = a.Settle(t.Context(), nil)
			}
			if err == nil && tt.reread != "" {
				_, err = a.Reread([]byte(tt.reread), nil)
			}
			switch {
			case tt.text != "" && err == nil:
				t.Errorf("the operation runs, want a refusal with %q", tt.text)
			case tt.text != "":
				wantRefusal(t, err, CodeRefused, tt.text)
			case err != nil:
				t.Errorf("the operation is refused: %v", err)
			default:
			}
			if !slices.Equal(s.asked, tt.asked) {
				t.Errorf("the schema was asked about %q, want %q", s.asked, tt.asked)
			}
		})
	}
}

// TestSettleInHalves checks that a caller which has more to ask of an operation
// than its rules do registers the document after that alone.
func TestSettleInHalves(t *testing.T) {
	t.Parallel()
	store := cacheOf(t)
	a, err := Admit(t.Context(), &Request{Query: "{a}", Hash: Hash("{a}")}, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.CheckDefaults(); err != nil {
		t.Fatal(err)
	}
	if len(a.rules) != 1 || a.CheckDefaults() != nil || len(a.rules) != 1 {
		t.Errorf("the defaults were checked %d times, want once", len(a.rules))
	}
	if store.Bytes() != 0 || a.Operation() == nil {
		t.Errorf("the store has %d bytes, and the operation is %v, before Register", store.Bytes(), a.Operation())
	}
	a.Register(t.Context(), store)
	if d, ok, _ := store.Document(t.Context(), Hash("{a}")); !ok || d != "{a}" || a.Operation() != nil {
		t.Errorf("Register leaves the document %q and the operation %v", d, a.Operation())
	}
}

// TestReadmit checks that a request which the Node sends again passes only what
// the rules ask of its operation by then, and that a trusted document has it
// whichever way that document writes it.
func TestReadmit(t *testing.T) {
	t.Parallel()
	const document = "query A { a, b }\nquery B { b { ...F } }\nfragment F on T { c } # d"
	narrow := DefaultRules()
	narrow.Limits.MaxFields = 1
	trusts := func(documents ...string) Rules {
		return Rules{Limits: DefaultLimits(), Trusted: trustedOf(t, documents...)}
	}
	saved := func(t *testing.T, r *Request) string {
		t.Helper()
		o, err := r.Operation()
		if err != nil {
			t.Fatal(err)
		}
		q, _, err := o.QueryString("", nil)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	tests := []struct {
		name  string
		run   string
		rules []Rules
		code  string
		text  string
	}{
		{"no rules", "A", nil, "", ""},
		{"within the limits", "A", []Rules{DefaultRules()}, "", ""},
		{"past a limit that is another by now", "A", []Rules{DefaultRules(), narrow}, CodeRefused, "over the limit of 1"},
		{"persisted queries are off by now", "A", []Rules{{Limits: DefaultLimits()}}, "", ""},
		{"of the trusted document that it was read from", "A", []Rules{trusts(document)}, "", ""},
		{"the second operation of that document", "B", []Rules{trusts("{x}", document)}, "", ""},
		{"of another trusted document that has it", "B", []Rules{trusts("query B{b{...F}}fragment F on T{c}")}, "", ""},
		{"of a document that is not trusted by now", "A", []Rules{trusts("query A{a}", "query B{a b}")}, CodeRefused, "none of the trusted documents"},
		{"trusted once and not twice", "A", []Rules{trusts(document), trusts("{x}")}, CodeRefused, "none of the trusted documents"},
		{"beside a trusted document that is no GraphQL", "A", []Rules{trusts("{", "query A{...G}", document)}, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, err := DecodeQuery(saved(t, &Request{Query: document, OperationName: tt.run, Variables: []byte(`{"v":1}`)}), nil)
			if err != nil {
				t.Fatal(err)
			}
			a, err := Readmit(r)
			if err != nil {
				t.Fatal(err)
			}
			for _, rs := range tt.rules {
				if err = a.Check(rs); err != nil {
					break
				}
			}
			switch {
			case tt.code != "" && err == nil:
				t.Fatalf("%q runs, want %s", a.text, tt.code)
			case tt.code != "":
				wantRefusal(t, err, tt.code, tt.text)
			case err != nil:
				t.Errorf("%q is refused: %v", a.text, err)
			}
		})
	}
	for name, query := range map[string]string{
		"a mutation": "query=mutation%7Ba%7D", "a hash alone": "extensions=" + url.QueryEscape(strings.TrimPrefix(hashOf(document), `"extensions":`)),
	} {
		r, err := DecodeQuery(query, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := Readmit(r); err == nil {
			t.Errorf("%s runs again", name)
		}
	}
}

// TestAdmissionMemory checks what stays reserved for an operation: what its request was
// read into while its checks run, the document that the Node has for its hash too, only
// its canonical text after them, with what Reread has made of a body until that is over,
// and nothing in the end. The memory of nothing goes back that the Admission still has.
// One that is refused keeps nothing, whatever refuses it.
func TestAdmissionMemory(t *testing.T) {
	t.Parallel()
	const text = "query Q{a b}"
	document := "query Q { a, b } #" + strings.Repeat("c", 10<<10)
	docs := cacheOf(t, document)
	read := func(t *testing.T, l *allocs.Ledger, body string) *Request {
		t.Helper()
		r, err := DecodeBody([]byte(body), l)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for name, body := range map[string]string{
		"a document": `{"query":` + string(appendJSON(nil, document)) + `,"variables":{"v":1},"extensions":{"e":1}}`,
		"its hash":   `{` + hashOf(document) + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := &allocs.Ledger{Refusal: errNoRoom}
			r := read(t, l, body)
			a, err := Admit(t.Context(), r, docs)
			if err != nil {
				t.Fatal(err)
			}
			if l.Reserved <= int64(len(document)) {
				t.Errorf("%d bytes are reserved during the checks, with a document of %d", l.Reserved, len(document))
			}
			if err := a.Settle(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			settled := jsonval.StringSize(int64(len(text)))
			if l.Reserved != settled || a.Operation() != nil {
				t.Errorf("%d bytes are reserved after the checks, want the %d of the text and no operation", l.Reserved, settled)
			}
			if a.document != "" || r.Query != "" || r.Variables != nil || r.Extensions != nil {
				t.Errorf("a document of %d bytes, variables %q and extensions %q are there after the checks", len(a.document)+len(r.Query), r.Variables, r.Extensions)
			}
			o, err := a.Reread([]byte(`{"query":"query Q{a b}","variables":{"v":1}}`), l)
			if err != nil {
				t.Fatal(err)
			}
			if l.Reserved <= settled {
				t.Errorf("%d bytes are reserved with the request that the Policies have left", l.Reserved)
			}
			if o.Free(); l.Reserved != settled {
				t.Errorf("%d bytes are reserved once that request is over, want %d", l.Reserved, settled)
			}
			for _, body := range []string{`{"query":"{` + strings.Repeat("a ", 1001) + `}"}`, `{"query":"{"}`, `[`} {
				if _, err := a.Reread([]byte(body), l); err == nil || l.Reserved != settled {
					t.Errorf("Reread(%.20s) = %v, and %d bytes are reserved, want a refusal and %d", body, err, l.Reserved, settled)
				}
			}
			if a.Free(); l.Reserved != 0 || a.text != "" {
				t.Errorf("%d bytes are reserved in the end, with a text of %d", l.Reserved, len(a.text))
			}
		})
	}
	for name, body := range map[string]string{
		"a hash that nobody knows":      `{` + hashOf("{x}") + `}`,
		"a document with another hash":  `{"query":"{y}",` + hashOf("{x}") + `}`,
		"a document that is no GraphQL": `{"query":"{y"}`,
	} {
		l := &allocs.Ledger{Refusal: errNoRoom}
		if _, err := Admit(t.Context(), read(t, l, body), docs); err == nil || l.Reserved != 0 {
			t.Errorf("%s: %v, and %d bytes are reserved", name, err, l.Reserved)
		}
		if _, err := Readmit(read(t, l, `{"query":"{y"}`)); err == nil || l.Reserved != 0 {
			t.Errorf("Readmit: %v, and %d bytes are reserved", err, l.Reserved)
		}
	}
}
