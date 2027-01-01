// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// maxStored bounds the IDs of stored state an account keeps, the newest.
const maxStored = 1 << 12

// script is what the test told the mock to answer, and what the account
// knows.
type script struct {
	mu      sync.Mutex
	creds   Credentials
	queue   map[Operation][]Answer
	models  map[string]Answer
	set     map[Operation]Answer
	vectors map[string][]float64
	marks   []mark
	stored  []string
	// thoughts are what the account has signed, the newest maxStored of them.
	thoughts []thought
	serial   int
}

// mark flags the inputs of a moderation call that hold a phrase.
type mark struct {
	phrase     string
	categories []string
}

func newScript(c Credentials) *script {
	return &script{
		creds: c, queue: map[Operation][]Answer{}, models: map[string]Answer{}, set: map[Operation]Answer{},
		vectors: map[string][]float64{},
	}
}

// credentials returns what the account knows.
func (s *script) credentials() Credentials {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.creds
}

// next returns the answer to a call of op on model: the first of the queue,
// else the one set for the model, else the one set for the operation, else
// the mock's own.
func (s *script) next(op Operation, model string) Answer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q := s.queue[op]; len(q) > 0 {
		s.queue[op] = q[1:]
		return q[0]
	}
	if a, ok := s.models[model]; ok && op == Generate {
		return a
	}
	if a, ok := s.set[op]; ok {
		return a
	}
	if op == Generate {
		return Answer{Text: []string{"Hello", " from", " the", " mock"}}
	}
	return Answer{}
}

// mint returns a new ID that starts with prefix. IDs are numbered, never
// random.
func (s *script) mint(prefix string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.serial++
	return numbered(prefix, s.serial)
}

// numbered is the ID n that starts with prefix.
func numbered(prefix string, n int) string { return fmt.Sprintf("%s%024d", prefix, n) }

// store remembers ids as stored state of the account.
func (s *script) store(ids ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stored = append(s.stored, ids...)
	if over := len(s.stored) - maxStored; over > 0 {
		s.stored = slices.Clone(s.stored[over:])
	}
}

// known reports whether id names stored state of the account.
func (s *script) known(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.stored, id)
}

// embed returns the embedding of text in n dimensions.
func (s *script) embed(text string, n int) []float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.vectors[text]; ok {
		return v
	}
	return vector(text, n)
}

// flagged returns the categories of the phrases that input holds.
func (s *script) flagged(input string) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	hits := map[string]bool{}
	for _, m := range s.marks {
		if strings.Contains(input, m.phrase) {
			for _, c := range m.categories {
				hits[c] = true
			}
		}
	}
	return hits
}

// SetCredentials replaces what the account knows, as after a rotation.
func (s *Server) SetCredentials(c Credentials) error {
	if err := c.validate(s.cfg.Dialect); err != nil {
		return fmt.Errorf("mockai: %w", err)
	}
	s.script.mu.Lock()
	defer s.script.mu.Unlock()
	s.script.creds = c
	return nil
}

// Store makes ids name stored state of the account, as state from before
// the test does, and as signatures of reasoning that it has signed by then. A
// call that names an ID the account does not have is refused.
func (s *Server) Store(ids ...string) { s.script.store(ids...) }

// Enqueue answers the next calls of op with answers, one each and in their
// order, before any answer set for a model or the operation.
func (s *Server) Enqueue(op Operation, answers ...Answer) error {
	copies := make([]Answer, 0, len(answers))
	for i := range answers {
		a, err := s.checked(op, &answers[i])
		if err != nil {
			return fmt.Errorf("mockai: answer %d to %s: %w", i, op, err)
		}
		copies = append(copies, a)
	}
	s.script.mu.Lock()
	defer s.script.mu.Unlock()
	s.script.queue[op] = append(s.script.queue[op], copies...)
	return nil
}

// SetAnswer answers every call of op with a that no other answer is
// scripted for.
func (s *Server) SetAnswer(op Operation, a Answer) error {
	c, err := s.checked(op, &a)
	if err != nil {
		return fmt.Errorf("mockai: answer to %s: %w", op, err)
	}
	s.script.mu.Lock()
	defer s.script.mu.Unlock()
	s.script.set[op] = c
	return nil
}

// SetModel answers every completion of model with a, so concurrent calls of
// several models get answers of their own whatever order they arrive in.
func (s *Server) SetModel(model string, a Answer) error {
	c, err := s.checked(Generate, &a)
	if err != nil {
		return fmt.Errorf("mockai: answer of the model %s: %w", model, err)
	}
	s.script.mu.Lock()
	defer s.script.mu.Unlock()
	s.script.models[model] = c
	return nil
}

// SetEmbedding makes v the embedding of text, whatever dimensions a call
// asks for. Texts without one embed as unit vectors made from the text, in
// the dimensions asked for, else in DefaultDimensions.
func (s *Server) SetEmbedding(text string, v []float64) {
	s.script.mu.Lock()
	defer s.script.mu.Unlock()
	s.script.vectors[text] = slices.Clone(v)
}

// Flag makes the moderation endpoint report every input that contains phrase
// in categories, which Categories lists.
func (s *Server) Flag(phrase string, categories ...string) error {
	known := Categories(s.cfg.Dialect)
	for _, c := range categories {
		if !slices.Contains(known, c) {
			return fmt.Errorf("mockai: %s has no moderation category %q", s.cfg.Dialect, c)
		}
	}
	if len(categories) == 0 || phrase == "" {
		return errors.New("mockai: Flag needs a phrase and a category")
	}
	s.script.mu.Lock()
	defer s.script.mu.Unlock()
	s.script.marks = append(s.script.marks, mark{phrase, slices.Clone(categories)})
	return nil
}

// errBlocked is an answer that has content although gemini never answers a
// prompt it blocks.
var errBlocked = errors.New("StopBlocked is an answer without content")

// checked returns a copy of a, which must be an answer that some API of the
// dialect can send, streamed or whole: it encodes one to see.
func (s *Server) checked(op Operation, a *Answer) (Answer, error) {
	if err := a.validate(); err != nil {
		return Answer{}, err
	}
	var probes []*request
	switch d := s.cfg.Dialect; {
	case op == Generate:
		for _, w := range generating(d) {
			for _, stream := range []bool{true, false} {
				probes = append(probes, &request{op: op, wire: w, stream: stream, usage: stream})
			}
		}
	case !s.serves(op):
		return Answer{}, fmt.Errorf("%s has no such operation", d)
	case a.completion() != "":
		return Answer{}, fmt.Errorf("%s belongs to a completion", a.completion())
	default:
		probes = append(probes, &request{op: op, wire: probeWire(d), model: "probe", inputs: []string{"probe"}, dimensions: 1})
	}
	id := func(prefix string) string { return numbered(prefix, 0) }
	fits := false
	var first, place error
	for _, q := range probes {
		_, err := s.respond(q, a, id, id)
		switch {
		case err == nil && q.stream:
			return a.clone(), nil
		case err == nil:
			// Without a stream an error within one is a plain failure, which says
			// nothing of the stream the Fault is for.
			fits = a.Fault == nil || a.Fault.Kind != Report
		case errors.Is(err, errPlace):
			place = err
		case first == nil:
			first = err
		}
	}
	switch {
	case place != nil:
		// A document has every Position, so only a stream tells a wrong one.
		return Answer{}, place
	case fits:
		return a.clone(), nil
	default:
		return Answer{}, first
	}
}

// serves reports whether the dialect has the operation op.
func (s *Server) serves(op Operation) bool {
	d := s.cfg.Dialect
	switch op {
	case Generate:
		return true
	case Embed:
		return d != v1alpha1.AIDialectAnthropic && d != v1alpha1.AIDialectBedrock
	case Moderate:
		return Categories(d) != nil
	case CountTokens:
		return d != v1alpha1.AIDialectOllama
	case ListModels:
		return d != v1alpha1.AIDialectBedrock
	default:
		return false
	}
}

// probeWire is the form of the calls of d beside generation.
func probeWire(d v1alpha1.AIDialect) wire { return generating(d)[0] }
