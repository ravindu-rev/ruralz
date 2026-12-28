// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
)

// The fake server's vector side: what it says it is, sorted sets, Vector
// Sets and valkey-search indexes over its hashes, as far as the driver and
// the library use them, with the servers' own error texts. Its searches are
// exact scans.

// fakeIdentity is what INFO server and INFO modules say of a fake server,
// and the vector commands it knows.
type fakeIdentity struct {
	version, modules string
	vsim, ft         bool
}

// redisIdentity is a Redis server of version: Vector Sets since 8.0, and a
// module that is named search as valkey-search is.
func redisIdentity(version string) fakeIdentity {
	id := fakeIdentity{version: "redis_version:" + version + "\r\n"}
	if !strings.HasPrefix(version, "7.") {
		id.vsim = true
		id.modules = "module:name=vectorset,ver=1,api=1,filters=0,usedby=[],using=[],options=[handle-io-errors]\r\n" +
			"module:name=search,ver=81001,api=1,filters=0,usedby=[],using=[],options=[handle-io-errors]\r\n"
	}
	return id
}

// valkeyIdentity is a Valkey server of version that loaded valkey-search of
// the module version module, or no module for 0.
func valkeyIdentity(version string, module int) fakeIdentity {
	id := fakeIdentity{version: "redis_version:7.2.4\r\nserver_name:valkey\r\nvalkey_version:" + version + "\r\n"}
	if module != 0 {
		id.ft = true
		id.modules = "module:name=search,ver=" + strconv.Itoa(module) + ",api=1,filters=0,usedby=[],using=[],options=[]\r\n"
	}
	return id
}

// dragonflyIdentity is a Dragonfly server, whose own search is no
// valkey-search.
func dragonflyIdentity() fakeIdentity {
	return fakeIdentity{version: "redis_version:7.4.0\r\ndragonfly_version:df-v2.0.2\r\n", ft: true}
}

// The servers at the floors the design names, and newer.
func vectorSets() fakeIdentity   { return redisIdentity("8.4.6") }
func valkeySearch() fakeIdentity { return valkeyIdentity("9.0.1", 1<<16|2<<8) }

// fzset is a sorted set with its expiry in Unix ms (0: none).
type fzset struct {
	m   map[string]float64
	exp int64
}

// fvset is a Vector Set with its expiry in Unix ms (0: none).
type fvset struct {
	dim int
	m   map[string]felement
	exp int64
}

// felement is one element of a Vector Set.
type felement struct {
	v    []float32
	attr string
}

// findex is one valkey-search index: an exact scan over the hashes whose
// names start with prefix. hidden are the hashes that were there when the
// index was created without a scan of the keyspace.
type findex struct {
	prefix, metric string
	dims           int
	hidden         map[string]bool
}

// setIdentity makes the server another one, as an endpoint does that moves
// to another deployment: its run ID changes, and the connections it had are
// closed.
func (s *fakeServer) setIdentity(id fakeIdentity) {
	s.mu.Lock()
	s.identity = id
	s.runs++
	s.mu.Unlock()
	s.dropConns()
}

// loseIndexes forgets every index and keeps the hashes, as a server does
// that came back without its module's data.
func (s *fakeServer) loseIndexes() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.indexes)
}

// index returns a copy of the index name and whether it exists.
func (s *fakeServer) index(name string) (findex, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ix, ok := s.indexes[name]
	if !ok {
		return findex{}, false
	}
	return *ix, true
}

// setIndex puts an index of another definition under name.
func (s *fakeServer) setIndex(name string, ix findex) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.indexes[name] = &ix
}

// claim makes every search claim the cosine that lie returns for an entry at
// the cosine it is given; nil is the truth again.
func (s *fakeServer) claim(lie func(cos float64) float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claimed = lie
}

// cosine returns what a search says that the cosine of a and b is.
func (s *fakeServer) cosine(a, b []float32) float64 {
	cos := statestoretest.Cosine(a, b)
	if s.claimed != nil {
		return s.claimed(cos)
	}
	return cos
}

// scoreOf returns the score of member in the sorted set k.
func (s *fakeServer) scoreOf(k, member string) (float64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.zset(k).m[member]
	return v, ok
}

// infoCmd answers INFO: the server and modules sections for their names,
// and the reading of INFO memory for any other.
func (s *fakeServer) infoCmd(args []string) string {
	section := ""
	if len(args) > 1 {
		section = strings.ToLower(args[1])
	}
	switch section {
	case "server":
		sec, usec := s.timeNow()
		run := sha256.Sum256([]byte(s.addr + "/" + strconv.Itoa(s.runs)))
		return bulk("# Server\r\n" + s.identity.version + "run_id:" + hex.EncodeToString(run[:20]) + "\r\n" +
			"server_time_usec:" + strconv.FormatInt(sec*1_000_000+usec, 10) + "\r\n")
	case "modules":
		return bulk("# Modules\r\n" + s.identity.modules)
	default:
		return bulk(s.info)
	}
}

// vectorCmd answers the vector commands and those of the index registry; ok
// is false for any other, and for one the server's identity lacks. The
// caller holds s.mu.
func (s *fakeServer) vectorCmd(name string, args []string) (reply string, ok bool) {
	switch name {
	case "VSIM":
		if !s.identity.vsim {
			return "", false
		}
		if m := s.moved(args[1]); m != "" {
			return m, true
		}
		return s.vsim(args), true
	case "FT.SEARCH", "FT.CREATE", "FT.INFO", "FT.DROPINDEX":
		if !s.identity.ft {
			return "", false
		}
		if s.replica && (name == "FT.CREATE" || name == "FT.DROPINDEX") {
			return errorReply("READONLY You can't write against a read only replica."), true
		}
		switch name {
		case "FT.SEARCH":
			return s.ftSearch(args), true
		case "FT.CREATE":
			return s.ftCreate(args), true
		case "FT.INFO":
			return s.ftInfo(args), true
		default:
			if _, held := s.indexes[args[1]]; !held {
				return noIndex(args[1]), true
			}
			delete(s.indexes, args[1])
			return simple("OK"), true
		}
	case "ZADD", "ZMSCORE", "ZRANGEBYSCORE", "ZREMRANGEBYSCORE":
		if m := s.moved(args[1]); m != "" {
			return m, true
		}
		if s.replica && (name == "ZADD" || name == "ZREMRANGEBYSCORE") {
			return errorReply("READONLY You can't write against a read only replica."), true
		}
		return s.zsetCmd(name, args), true
	default:
		return "", false
	}
}

// zsetCmd answers the sorted set commands of the index registry.
func (s *fakeServer) zsetCmd(name string, args []string) string {
	switch name {
	case "ZADD":
		known, pairs := false, args[min(2, len(args)):]
		if len(pairs) > 0 && pairs[0] == "XX" {
			known, pairs = true, pairs[1:]
		}
		if len(pairs) < 3 || pairs[0] != "GT" || len(pairs)%2 != 1 {
			return errorReply("ERR syntax error")
		}
		added := int64(0)
		for i := len(args) - len(pairs) + 1; i < len(args); i += 2 {
			score, err := strconv.ParseFloat(args[i], 64)
			if err != nil {
				return errorReply("ERR value is not a valid float")
			}
			old, held := s.zset(args[1]).m[args[i+1]]
			if !held && known {
				continue
			}
			if !held {
				added++
			}
			if !held || score > old {
				s.zadd(args[1], score, args[i+1])
			}
		}
		return integer(added)
	case "ZMSCORE":
		items := make([]string, 0, len(args)-2)
		for _, m := range args[2:] {
			if v, held := s.zset(args[1]).m[m]; held {
				items = append(items, ","+strconv.FormatFloat(v, 'g', 17, 64)+"\r\n")
			} else {
				items = append(items, null)
			}
		}
		return array(items...)
	default:
		if len(args) != 4 || args[2] != "-inf" || !strings.HasPrefix(args[3], "(") {
			return errorReply("ERR min or max is not a float")
		}
		upto, err := strconv.ParseFloat(args[3][1:], 64)
		if err != nil {
			return errorReply("ERR min or max is not a float")
		}
		names := s.zrange(args[1], math.Inf(-1), upto, false, true, -1)
		if name == "ZREMRANGEBYSCORE" {
			s.zrem(args[1], names...)
			return integer(int64(len(names)))
		}
		items := make([]string, len(names))
		for i, n := range names {
			items[i] = bulk(n)
		}
		return array(items...)
	}
}

// floats reads a blob of little-endian 32-bit floats.
func floats(b string) []float32 {
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32([]byte(b[4*i : 4*i+4])))
	}
	return out
}

// vsim answers VSIM key FP32 blob with the options the driver sends.
func (s *fakeServer) vsim(args []string) string {
	if len(args) < 4 || args[2] != "FP32" {
		return errorReply("ERR invalid vector specification")
	}
	count, epsilon, since := 10, 2.0, math.Inf(-1)
	scores, attribs := false, false
	for i := 4; i < len(args); i++ {
		opt := args[i]
		switch opt {
		case "WITHSCORES":
			scores = true
			continue
		case "WITHATTRIBS":
			attribs = true
			continue
		}
		i++
		if i >= len(args) {
			return errorReply("ERR syntax error in 'VSIM' command")
		}
		var err error
		switch opt {
		case "COUNT":
			count, err = strconv.Atoi(args[i])
		case "EF", "FILTER-EF":
			_, err = strconv.Atoi(args[i])
		case "EPSILON":
			epsilon, err = strconv.ParseFloat(args[i], 64)
		case "FILTER":
			at, found := strings.CutPrefix(args[i], ".t >= ")
			if !found {
				return errorReply("ERR syntax error in FILTER expression near: " + args[i])
			}
			since, err = strconv.ParseFloat(at, 64)
		default:
			return errorReply("ERR syntax error in 'VSIM' command")
		}
		if err != nil {
			return errorReply("ERR invalid " + opt)
		}
	}
	set := s.vset(args[1])
	if len(set.m) == 0 {
		return array()
	}
	q := floats(args[3])
	if len(q) != set.dim {
		return errorReply(fmt.Sprintf("ERR Vector dimension mismatch - got %d but set has %d", len(q), set.dim))
	}
	type hit struct {
		id    string
		score float64
	}
	var hits []hit
	for id, e := range set.m {
		at, _, _ := strings.Cut(strings.TrimPrefix(e.attr, `{"t":`), ",")
		stored, err := strconv.ParseFloat(at, 64)
		if err != nil || stored < since {
			continue
		}
		if score := (1 + s.cosine(q, e.v)) / 2; score >= 1-epsilon {
			hits = append(hits, hit{id, score})
		}
	}
	slices.SortFunc(hits, func(a, b hit) int {
		return cmp.Or(cmp.Compare(b.score, a.score), strings.Compare(a.id, b.id))
	})
	hits = hits[:min(count, len(hits))]
	if !scores || !attribs {
		return errorReply("ERR the fake server answers VSIM only WITHSCORES and WITHATTRIBS")
	}
	out := "%" + strconv.Itoa(len(hits)) + "\r\n"
	for _, h := range hits {
		out += bulk(h.id) + array(","+strconv.FormatFloat(h.score, 'g', 17, 64)+"\r\n", bulk(set.m[h.id].attr))
	}
	return out
}

// noIndex is valkey-search's answer for an index it does not hold.
func noIndex(name string) string {
	return errorReply("Index with name '" + name + "' not found in database 0")
}

// ftCreate answers the FT.CREATE of the driver.
func (s *fakeServer) ftCreate(args []string) string {
	spec := strings.Join(args[2:], " ")
	m := regexp.MustCompile(`^ON HASH PREFIX 1 (\S+) (SKIPINITIALSCAN )?SCHEMA v VECTOR FLAT 6 TYPE FLOAT32 DIM (\d+) DISTANCE_METRIC COSINE p TAG t NUMERIC$`).FindStringSubmatch(spec)
	if m == nil {
		return errorReply("Invalid parameters: " + spec)
	}
	if _, held := s.indexes[args[1]]; held {
		return errorReply("Index " + args[1] + " in database 0 already exists.")
	}
	dims, _ := strconv.Atoi(m[3])
	ix := &findex{prefix: m[1], metric: "COSINE", dims: dims, hidden: map[string]bool{}}
	if m[2] != "" {
		for k := range s.hashes {
			if strings.HasPrefix(k, ix.prefix) {
				ix.hidden[k] = true
			}
		}
	}
	s.indexes[args[1]] = ix
	return simple("OK")
}

// ftInfo answers FT.INFO as valkey-search 1.2 does.
func (s *fakeServer) ftInfo(args []string) string {
	ix, held := s.indexes[args[1]]
	if !held {
		return noIndex(args[1])
	}
	attribute := func(name, kind string, more ...string) string {
		return array(append([]string{bulk("identifier"), bulk(name), bulk("attribute"), bulk(name), bulk("user_indexed_memory"), integer(0), bulk("type"), bulk(kind)}, more...)...)
	}
	return array(
		bulk("index_name"), bulk(args[1]),
		bulk("index_definition"), array(bulk("key_type"), bulk("HASH"), bulk("prefixes"), array(bulk(ix.prefix)), bulk("default_score"), bulk("1")),
		bulk("attributes"), array(
			attribute("t", "NUMERIC", bulk("size"), bulk("0")),
			attribute("v", "VECTOR", bulk("index"), array(bulk("capacity"), integer(10240), bulk("dimensions"), integer(int64(ix.dims)),
				bulk("distance_metric"), bulk(ix.metric), bulk("size"), bulk("0"), bulk("data_type"), bulk("FLOAT32"),
				bulk("algorithm"), array(bulk("name"), bulk("FLAT"), bulk("block_size"), integer(1024)))),
			attribute("p", "TAG", bulk("SEPARATOR"), bulk(","), bulk("CASESENSITIVE"), bulk("0"), bulk("size"), bulk("0")),
		),
		bulk("num_docs"), bulk("0"),
		bulk("state"), bulk("ready"),
	)
}

// ftSearch answers the FT.SEARCH of the driver: the nearest hash of one
// partition tag among those stored since a time.
func (s *fakeServer) ftSearch(args []string) string {
	ix, held := s.indexes[args[1]]
	if !held {
		return noIndex(args[1])
	}
	if len(args) < 3 {
		return errorReply("ERR wrong number of arguments for 'FT.SEARCH' command")
	}
	q := regexp.MustCompile(`^@p:\{([0-9a-f]{128})\} @t:\[(\d+) \+inf\]=>\[KNN 1 @v \$q AS d\]$`).FindStringSubmatch(args[2])
	if q == nil {
		return errorReply("Invalid filter expression: `" + args[2] + "`")
	}
	since, _ := strconv.ParseInt(q[2], 10, 64)
	var blob string
	var returned []string
	for i := 3; i < len(args); {
		switch rest := args[i:]; {
		case rest[0] == "LOCALONLY":
			i++
		case len(rest) >= 4 && rest[0] == "PARAMS" && rest[1] == "2" && rest[2] == "q":
			blob = rest[3]
			i += 4
		case len(rest) >= 2 && rest[0] == "RETURN":
			n, err := strconv.Atoi(rest[1])
			if err != nil || n < 1 || n > len(rest)-2 {
				return errorReply("Bad arguments for RETURN: Missing argument")
			}
			returned = rest[2 : 2+n]
			i += 2 + n
		case len(rest) >= 3 && strings.Join(rest[:3], " ") == "LIMIT 0 1":
			i += 3
		case len(rest) >= 2 && rest[0] == "DIALECT" && rest[1] == "2":
			i += 2
		case len(rest) >= 2 && rest[0] == "TIMEOUT":
			if n, err := strconv.Atoi(rest[1]); err != nil || n < 1 || n > 60_000 {
				return errorReply("TIMEOUT must be a positive integer greater than 0 and cannot exceed 60000.")
			}
			i += 2
		default:
			return errorReply(fmt.Sprintf("Unexpected argument at position %d: `%s`", i, rest[0]))
		}
	}
	if len(blob) != 4*ix.dims {
		return errorReply(fmt.Sprintf("Error parsing vector similarity parameters: query vector blob size (%d) does not match index's expected size (%d).", len(blob), 4*ix.dims))
	}
	best, bestCos := "", math.Inf(-1)
	for k, h := range s.hashes {
		at, err := strconv.ParseInt(h.f["t"], 10, 64)
		if !strings.HasPrefix(k, ix.prefix) || ix.hidden[k] || !s.live(h.exp) || h.f["p"] != q[1] || err != nil || at < since || len(h.f["v"]) != len(blob) {
			continue
		}
		if c := s.cosine(floats(blob), floats(h.f["v"])); c > bestCos || c == bestCos && k < best {
			best, bestCos = k, c
		}
	}
	if best == "" {
		return array(integer(0))
	}
	h := s.hashes[best]
	var fields []string
	for _, name := range returned {
		value, held := h.f[name]
		if name == "d" {
			value, held = strconv.FormatFloat(1-bestCos, 'g', 12, 64), true
		}
		if held {
			fields = append(fields, bulk(name), bulk(value))
		}
	}
	return array(integer(1), bulk(best), array(fields...))
}

// The keyspace of sorted sets and Vector Sets; the caller holds s.mu.

// zset returns the live sorted set k, or an empty one that is not stored.
func (s *fakeServer) zset(k string) *fzset {
	z, ok := s.zsets[k]
	if !ok || !s.live(z.exp) {
		delete(s.zsets, k)
		return &fzset{m: map[string]float64{}}
	}
	return z
}

// zadd writes one member of the sorted set k, creating it.
func (s *fakeServer) zadd(k string, score float64, member string) {
	z := s.zset(k)
	z.m[member] = score
	s.zsets[k] = z
}

// zrem removes members of the sorted set k; an emptied set is deleted.
func (s *fakeServer) zrem(k string, members ...string) {
	z := s.zset(k)
	for _, m := range members {
		delete(z.m, m)
	}
	if len(z.m) == 0 {
		delete(s.zsets, k)
	}
}

// zrange returns the members of the sorted set k whose scores lie from lo to
// hi, by score and then by name, without the members at an open bound, and at
// most limit of them (-1: all).
func (s *fakeServer) zrange(k string, lo, hi float64, openLo, openHi bool, limit int) []string {
	type entry struct {
		m string
		s float64
	}
	var es []entry
	for m, v := range s.zset(k).m {
		if v < lo || v > hi || openLo && v == lo || openHi && v == hi {
			continue
		}
		es = append(es, entry{m, v})
	}
	slices.SortFunc(es, func(a, b entry) int { return cmp.Or(cmp.Compare(a.s, b.s), strings.Compare(a.m, b.m)) })
	if limit >= 0 {
		es = es[:min(limit, len(es))]
	}
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.m
	}
	return out
}

// vset returns the live Vector Set k, or an empty one that is not stored.
func (s *fakeServer) vset(k string) *fvset {
	v, ok := s.vsets[k]
	if !ok || !s.live(v.exp) {
		delete(s.vsets, k)
		return &fvset{m: map[string]felement{}}
	}
	return v
}

// elements returns the names of the entries in the partition at key: its
// Vector Set's elements, or the live hashes whose names start with it.
func (s *fakeServer) elements(key string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id := range s.vset(key).m {
		out = append(out, id)
	}
	for k, h := range s.hashes {
		if id, ok := strings.CutPrefix(k, key+":"); ok && s.live(h.exp) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// tamperVector rewrites the attributes of one element of the Vector Set k.
func (s *fakeServer) tamperVector(k, id string, edit func(string) string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.vset(k).m[id]
	if !ok {
		return false
	}
	e.attr = edit(e.attr)
	s.vsets[k].m[id] = e
	return true
}

// blobOf writes v as little-endian 32-bit floats.
func blobOf(v []float32) string {
	var b []byte
	for _, f := range v {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(f))
	}
	return string(b)
}

// attributesOf are the attributes of an element that holds r.
func attributesOf(r statestoretest.SemanticRecord) string {
	return `{"t":` + strconv.FormatInt(r.At, 10) + `,"s":1,"v":"` + base64.StdEncoding.EncodeToString(r.Sealed) + `"}`
}

// recordAt returns what a server says of the entry named name of k: at and
// sealed as it stores them, in a Vector Set as the text of its attributes.
func recordAt(k statestore.SemanticKey, name keys.EntryID, vector []float32, at, sealed string) (statestoretest.SemanticRecord, bool) {
	r := statestoretest.SemanticRecord{Key: k, Name: name, Vector: vector, Sealed: []byte(sealed)}
	ms, err := strconv.ParseInt(at, 10, 64)
	r.At = ms
	return r, err == nil
}

// record returns the entry of v in k's partition as it stands; false without
// one.
func (s *fakeServer) record(k statestore.SemanticKey, v []float32) (statestoretest.SemanticRecord, bool) {
	unit, name := statestoretest.UnitVector(v)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identity.vsim {
		e := s.vset(string(keys.AppendSemanticPartition(nil, k.Index.ID(), k.Principal, k.Partition))).m[string(keys.AppendEntryID(nil, name))]
		at, sealed, ok := readAttributes(e.attr)
		return statestoretest.SemanticRecord{Key: k, Name: name, Vector: unit, At: at, Sealed: sealed}, ok
	}
	f := s.hash(string(keys.AppendSemanticEntry(nil, k.Index.ID(), k.Principal, k.Partition, name))).f
	return recordAt(k, name, unit, f[keys.FieldStored], f[keys.FieldPayload])
}

// put writes r past the library, as whoever can write to the server could.
func (s *fakeServer) put(r statestoretest.SemanticRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identity.vsim {
		s.vadd(string(keys.AppendSemanticPartition(nil, r.Key.Index.ID(), r.Key.Principal, r.Key.Partition)),
			blobOf(r.Vector), string(keys.AppendEntryID(nil, r.Name)), attributesOf(r))
		return
	}
	s.hset(string(keys.AppendSemanticEntry(nil, r.Key.Index.ID(), r.Key.Principal, r.Key.Partition, r.Name)),
		keys.FieldVector, blobOf(r.Vector), keys.FieldPartition, string(keys.AppendSemanticTag(nil, r.Key.Principal, r.Key.Partition)),
		keys.FieldStored, strconv.FormatInt(r.At, 10), keys.FieldSize, "1", keys.FieldPayload, string(r.Sealed))
}

// keysLike returns the live keys whose names start with prefix, sorted.
func (s *fakeServer) keysLike(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	add := func(k string, exp int64) {
		if strings.HasPrefix(k, prefix) && s.live(exp) {
			out = append(out, k)
		}
	}
	for k, v := range s.strs {
		add(k, v.exp)
	}
	for k, v := range s.hashes {
		add(k, v.exp)
	}
	for k, v := range s.zsets {
		add(k, v.exp)
	}
	for k, v := range s.vsets {
		add(k, v.exp)
	}
	slices.Sort(out)
	return out
}

// members returns the members of the sorted set k by their scores.
func (s *fakeServer) members(k string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.zrange(k, math.Inf(-1), math.Inf(1), false, false, -1)
}

// fields returns a copy of the hash k.
func (s *fakeServer) fields(k string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.hash(k).f)
}

// remove deletes k, as another client could.
func (s *fakeServer) remove(k string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.del(k)
}

// ttlOf returns the remaining life of k: negative when it is missing or has
// no expiry.
func (s *fakeServer) ttlOf(k string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Duration(s.pttl(k)) * time.Millisecond
}

// What the store script returns.
const (
	libStored = iota + 1
	libKept
	libLate
	libPartitionFull
	libPrincipalFull
	libPrincipalBytes
)

// Patterns of the library's string.match calls.
func libShareRE() *regexp.Regexp { return regexp.MustCompile(`^(\d+):(\d+)$`) }
func libAttrRE() *regexp.Regexp  { return regexp.MustCompile(`^\{"t":(\d+),"s":(\d+),`) }

// libShare is the library's share.
func libShare(v string) (n, b float64) {
	m := libShareRE().FindStringSubmatch(v)
	if m == nil {
		return 0, 0
	}
	n, _ = strconv.ParseFloat(m[1], 64)
	b, _ = strconv.ParseFloat(m[2], 64)
	return n, b
}

// libMember reads a member of a partition's order, <id>:<bytes>:<time>.
func libMember(m string) (id string, size, at float64) {
	p := strings.Split(m, ":")
	size, _ = strconv.ParseFloat(p[1], 64)
	at, _ = strconv.ParseFloat(p[2], 64)
	return p[0], size, at
}

// libSemantic is the library's v and w operations.
func (s *fakeServer) libSemantic(op string, keys, argv []string, nowMs int64) string {
	if len(keys) < 4 {
		return errorReply(badArgs)
	}
	number := func(i int) (float64, bool) {
		v, _ := luaArg(argv, i)
		return libCount(v)
	}
	field, _ := luaArg(argv, 2)
	id, _ := luaArg(argv, 3)
	ttl, ok4 := number(4)
	delay, ok5 := number(5)
	size, ok6 := number(6)
	maxPartition, ok7 := number(7)
	maxPrincipal, ok8 := number(8)
	maxBytes, ok9 := number(9)
	trim, ok10 := number(10)
	vector, _ := luaArg(argv, 11)
	payload, okPayload := luaArg(argv, 12)
	tag, okTag := luaArg(argv, 13)
	if !ok4 || ttl < 1 || !ok5 || !ok6 || !ok7 || !ok8 || !ok9 || !ok10 || !okPayload || op == opSearchHash && !okTag {
		return bad("entry")
	}
	if delay >= ttl {
		return integer(libLate)
	}
	now := float64(nowMs)
	at := now - delay

	// Everything is read first.
	ledger := s.hash(keys[2])
	mine, _ := ledger.get(field)
	text, _ := ledger.get("n")
	total, okTotal := libCount(text)
	text, _ = ledger.get("b")
	bytes, okBytes := libCount(text)
	fields, parts := len(ledger.f), len(s.zset(keys[3]).m)
	broken := fields+parts > 0 && (fields != parts+2 || !okTotal || !okBytes)
	var gone []string
	if broken || fields == 0 {
		total, bytes, mine = 0, 0, ""
	} else {
		gone = s.zrange(keys[3], math.Inf(-1), now, false, true, int(trim))
	}
	for _, g := range gone {
		held, _ := ledger.get(g)
		n, b := libShare(held)
		total -= n
		bytes -= b
		if g == field {
			mine = ""
		}
	}

	entries, weight := libShare(mine)
	ordered := float64(len(s.zset(keys[1]).m))
	lives := float64(s.pttl(keys[1]))
	elements := ordered
	if op == opVectorSet {
		elements = float64(len(s.vset(keys[0]).m))
	}
	lost := ordered != entries || elements != ordered
	if lost {
		total -= entries
		bytes -= weight
		entries, weight, lives = 0, 0, 0
	}

	// The entry that this one replaces.
	var tText, sText string
	if op == opSearchHash {
		h := s.hash(keys[0])
		tText, _ = h.get("t")
		sText, _ = h.get("s")
	} else if !lost {
		if m := libAttrRE().FindStringSubmatch(s.vset(keys[0]).m[id].attr); m != nil {
			tText, sText = m[1], m[2]
		}
	}
	t, okT := libCount(tText)
	sz, okS := libCount(sText)
	if okT && t > at {
		return integer(libKept)
	}
	old := ""
	if okT && okS && !lost {
		old = id + ":" + luaInt(sz) + ":" + luaInt(t)
		if _, held := s.zset(keys[1]).m[old]; !held {
			old = ""
		}
	}

	// At most trim entries go.
	type move struct {
		name string
		dies float64
	}
	var drops []string
	var moves []move
	expired := 0
	if !lost {
		drops = s.zrange(keys[1], math.Inf(-1), now, false, true, int(trim))
		expired = len(drops)
		for _, long := range s.zrange(keys[1], now+ttl, math.Inf(1), true, false, int(trim)-expired) {
			name, _, stored := libMember(long)
			dies := stored + ttl
			if dies < now {
				drops = append(drops, long)
			} else if dies <= now+ttl && name != id {
				moves = append(moves, move{long, dies})
			}
		}
	}
	freed, freedBytes := float64(len(drops)), 0.0
	for _, d := range drops {
		_, b, _ := libMember(d)
		freedBytes += b
		if d == old {
			old = ""
		}
	}
	if old != "" {
		freed++
		freedBytes += sz
	}
	entries += 1 - freed
	weight += size - freedBytes
	total += 1 - freed
	bytes += size - freedBytes
	switch {
	case entries > maxPartition:
		return integer(libPartitionFull)
	case total > maxPrincipal:
		return integer(libPrincipalFull)
	case bytes > maxBytes:
		return integer(libPrincipalBytes)
	}

	expires := int64(now + max(ttl, lives))
	if lost && ordered > 0 {
		s.del(keys[1])
	}
	if op == opVectorSet {
		if lost && elements > 0 {
			s.del(keys[0])
		}
		if err := s.vadd(keys[0], vector, id, `{"t":`+luaInt(at)+`,"s":`+luaInt(size)+`,"v":"`+payload+`"}`); err != "" {
			return err
		}
		s.pexpireAt(keys[0], expires)
	} else {
		s.hset(keys[0], "v", vector, "p", tag, "t", luaInt(at), "s", luaInt(size), "e", payload)
		s.pexpireAt(keys[0], int64(at+ttl))
	}
	prefix := keys[0][:len(keys[0])-len(id)]
	for i, d := range drops {
		name, _, _ := libMember(d)
		if name != id {
			if op == opVectorSet {
				s.vrem(keys[0], name)
			} else if i >= expired {
				s.del(prefix + name)
			}
		}
		s.zrem(keys[1], d)
	}
	for _, m := range moves {
		if op == opSearchHash {
			name, _, _ := libMember(m.name)
			s.pexpireAt(prefix+name, int64(m.dies))
		}
		s.zadd(keys[1], m.dies, m.name)
	}
	if old != "" {
		s.zrem(keys[1], old)
	}
	s.zadd(keys[1], at+ttl, id+":"+luaInt(size)+":"+luaInt(at))
	s.pexpireAt(keys[1], expires)
	if broken {
		s.del(keys[2])
		s.del(keys[3])
	}
	s.hset(keys[2], "n", luaInt(total), "b", luaInt(bytes), field, luaInt(entries)+":"+luaInt(weight))
	s.zadd(keys[3], float64(expires), field)
	for _, g := range gone {
		if g != field {
			s.hdel(keys[2], g)
			s.zrem(keys[3], g)
		}
	}
	if s.pttl(keys[2]) < expires-nowMs {
		s.pexpireAt(keys[2], expires)
		s.pexpireAt(keys[3], expires)
	}
	return integer(libStored)
}

// vadd writes one element of the Vector Set k, creating it.
func (s *fakeServer) vadd(k, blob, id, attr string) string {
	set, v := s.vset(k), floats(blob)
	if len(set.m) == 0 {
		set.dim = len(v)
	}
	if len(v) != set.dim || len(blob) != 4*set.dim || set.dim == 0 {
		return errorReply(fmt.Sprintf("ERR Vector dimension mismatch - got %d but set has %d", len(v), set.dim))
	}
	set.m[id] = felement{v: v, attr: attr}
	s.vsets[k] = set
	return ""
}

// vrem removes one element of the Vector Set k; an emptied set is deleted.
func (s *fakeServer) vrem(k, id string) {
	set := s.vset(k)
	delete(set.m, id)
	if len(set.m) == 0 {
		delete(s.vsets, k)
	}
}
