-- Copyright 2026 Revington
-- SPDX-License-Identifier: Apache-2.0

-- ruralz_v1.lua is the script library of the redis State Store driver,
-- State Store layout version 1
-- (docs/architecture/11-scalability-and-distributed-state.md "State client
-- and RZ-STS error codes"). Nodes load it with SCRIPT LOAD at connect,
-- reconnect and failover, and run it only with EVALSHA. ARGV[1] names the
-- operation. Every key it touches shares one hash slot and is in KEYS, but
-- for the entries w drops, whose names it reads in their partition's order.
--
--   c  consumptive calls of one slot, in order, stopping after the first
--      deny: g runs GCRA over every limit of one ratelimit Policy with the
--      server's TIME, charging config.cost emission intervals and
--      updating the TATs only if all allow; q reserves config.cost
--      Quota units, all or none, in the window the server's TIME picks
--      from the Node's two candidates, each an epoch-aligned window or a
--      UTC calendar month given as its start and end; p adds a Plugin
--      increment to a guest key's integer, the key taking the given TTL
--      when it has no expiry, and returns the new value as text; b
--      reserves the amounts of one Token Budget on its counters, windows
--      picked as q's are, if every counter covers its amount, and leaves a
--      record of the reservation. The script's budgets reserve together,
--      after its last call allowed, or not at all
--   t  settles a Token Budget reservation once: moves each counter its
--      record names by the difference between the charge and the amount
--      reserved, within 0 and MAX_COUNT, and deletes the record; a counter
--      that expired stays gone
--   r  returns a reservation's units, never below 0 and never creating a
--      key
--   n  the generation step of a Response Cache store, refresh or
--      end-stale, on the URI's generation key: c creates it holding the
--      Node's token unless a key exists (SET NX), h checks that it holds
--      the token and renews its 26 h TTL, v only checks; a store or lease
--      write runs its partition step only after this step applied, since
--      the two keys hash to different cluster slots
--   s  stores a Response Cache variant under the 1 s fill lease, its
--      store time the server time less the write's receipt delay
--   f  rewrites a variant with an entry a 304 freshened or a full
--      response replaced, under the revalidation lease, its store time
--      the server time less the write's receipt delay
--   x  ends a variant's stale window, under the revalidation lease
--   i  bumps a URI's generation key to the Node's token
--   v  stores a Semantic Cache entry as an element of its partition's
--      Vector Set, w as a hash that a valkey-search index covers, in place
--      of an older entry with the same vector, its time the server time
--      less the write's receipt delay. It holds the caps of the partition
--      and of the principal, trims expired entries, refreshes the expiry of
--      the partition's keys, and returns what it did
--
-- Numbers cross as text: TATs with %.17g, which reads back exactly,
-- integers with %.0f, so no server's number conversion rounds them.
-- Generation tokens are 32 lowercase hex characters.

local op = ARGV[1]
local clock = redis.call('TIME')
local sec = tonumber(clock[1])
local usec = tonumber(clock[2])
local now_ms = sec * 1000 + math.floor(usec / 1000)

-- A variant digest is 64 hex characters; a partition keeps 8 variants and
-- lives at most 25 h; a generation key holds a 32-character token for
-- 26 h after its creation, a bump or a store under it.
local DIGEST = 64
local MAX_ORDER = 8 * DIGEST
local MAX_PARTITION_TTL = 90000000
local TOKEN = 32
local GENERATION_TTL = '93600000'

-- A Token Budget counter holds at most 2^53 - 1, up to which numbers are
-- exact; the record of a reservation lives as long as its counters, at most
-- 24 h.
local MAX_COUNT = 9007199254740991
local RESERVATION_TTL = 86400000

-- What v and w return: the entry is stored, an entry with a newer time
-- stays, the entry had expired before it came, or it stays out at the cap of
-- the partition's entries, the principal's entries or the principal's bytes.
local STORED, KEPT, LATE = 1, 2, 3
local PARTITION_FULL, PRINCIPAL_FULL, PRINCIPAL_BYTES = 4, 5, 6

local function int(n)
  return string.format('%.0f', n)
end

local function bad(what)
  return redis.error_reply('ERR ruralz_v1 bad ' .. what)
end

-- tokenok reports a generation token: 32 lowercase hex characters.
local function tokenok(t)
  return t ~= nil and string.len(t) == TOKEN and not string.find(t, '[^0-9a-f]')
end

-- count returns the number of a Token Budget counter, amount or charge, or
-- of a Semantic Cache time, size or cap: a whole number of at most
-- MAX_COUNT, written as INCRBY takes it; nil for any other text.
local function count(v)
  if v == '0' or string.find(v, '^[1-9]%d*$') then
    local n = tonumber(v)
    if n <= MAX_COUNT then
      return n
    end
  end
  return nil
end

-- drop returns the variant order without variant v.
local function drop(order, v)
  local i = 1
  while i <= string.len(order) do
    if string.sub(order, i, i + DIGEST - 1) == v then
      return string.sub(order, 1, i - 1) .. string.sub(order, i + DIGEST)
    end
    i = i + DIGEST
  end
  return order
end

-- extend returns a partition TTL in milliseconds: the larger of its
-- remaining TTL and ttl, at most 25 h.
local function extend(key, ttl)
  local left = redis.call('PTTL', key)
  if left > ttl then
    ttl = left
  end
  if ttl > MAX_PARTITION_TTL then
    ttl = MAX_PARTITION_TTL
  end
  return ttl
end

-- share returns the entries and the bytes that a principal's ledger counts
-- for one partition, none without a count.
local function share(v)
  local n, b = string.match(v or '', '^(%d+):(%d+)$')
  if not n then
    return 0, 0
  end
  return tonumber(n), tonumber(b)
end

if op == 'c' then
  -- GCRA time: microseconds since 2026-01-01T00:00:00Z, exact as a double.
  local now = (sec - 1767225600) * 1000000 + usec
  local out = {clock[1], clock[2]}
  local calls = tonumber(ARGV[2])
  if not calls then
    return bad('calls')
  end
  local a = 3
  local k = 1
  -- What the budgets reserve once every call allowed, nil without one:
  -- their records, the record keys taken, their additions, and the sum of
  -- those additions per counter.
  local records, taken, adds, pending
  for c = 1, calls do
    local kind = ARGV[a]
    if kind == 'g' then
      -- cost units conform when TAT - now is at most tau - (cost - 1) * T;
      -- an allow advances each TAT by cost * T.
      local cost = tonumber(ARGV[a + 1])
      if not cost or cost < 1 or cost ~= math.floor(cost) then
        return bad('cost')
      end
      local n = tonumber(ARGV[a + 2])
      if not n or n < 0 then
        return bad('limits')
      end
      a = a + 3
      local tats = {}
      local ts = {}
      local taus = {}
      local allowed = true
      for i = 1, n do
        local t = tonumber(ARGV[a])
        local tau = tonumber(ARGV[a + 1])
        if not t or not tau or t <= 0 or tau < 0 then
          return bad('limit')
        end
        a = a + 2
        local tat = now
        local v = redis.call('GET', KEYS[k + i - 1])
        if v then
          local stored = tonumber(v)
          if not stored then
            return bad('tat')
          end
          if stored > now then
            tat = stored
          end
        end
        tats[i] = tat
        ts[i] = t
        taus[i] = tau
        local slack = tau - (cost - 1) * t
        if tat - now > slack then
          allowed = false
        end
      end
      local r = {0}
      if allowed then
        r[1] = 1
      end
      for i = 1, n do
        if allowed then
          local x = tats[i] + cost * ts[i]
          local px = math.ceil((x - now + taus[i]) / 1000)
          if px < 1 then
            px = 1
          end
          redis.call('SET', KEYS[k + i - 1], string.format('%.17g', x), 'PX', int(px))
        end
        r[i + 1] = string.format('%.17g', tats[i])
      end
      k = k + n
      out[#out + 1] = r
      if not allowed then
        return out
      end
    elseif kind == 'p' then
      -- A Plugin increment: INCRBY creates the key at 0; a key without an
      -- expiry takes ttl milliseconds. GET returns the new value as exact
      -- text, as a Lua number holds 53 bits.
      local delta = ARGV[a + 1]
      local ttl = tonumber(ARGV[a + 2])
      if not tonumber(delta) or not ttl or ttl < 1 or ttl ~= math.floor(ttl) then
        return bad('increment')
      end
      a = a + 3
      redis.call('INCRBY', KEYS[k], delta)
      if redis.call('PTTL', KEYS[k]) < 0 then
        redis.call('PEXPIRE', KEYS[k], int(ttl))
      end
      out[#out + 1] = {1, redis.call('GET', KEYS[k])}
      k = k + 1
    elseif kind == 'q' then
      -- The candidate [start, end) holding the server's now is charged:
      -- cost units if the count plus cost stays within the limit, else
      -- nothing. A new counter expires a window after its window closes.
      local limit = tonumber(ARGV[a + 1])
      local cost = tonumber(ARGV[a + 2])
      local sa = tonumber(ARGV[a + 3])
      local ea = tonumber(ARGV[a + 4])
      local sb = tonumber(ARGV[a + 5])
      local eb = tonumber(ARGV[a + 6])
      if not limit or not cost or not sa or not ea or not sb or not eb or limit < 0 or
          cost < 1 or cost ~= math.floor(cost) or ea <= sa or eb <= sb then
        return bad('quota')
      end
      a = a + 7
      local key, ws, we
      if sa <= now_ms and now_ms < ea then
        key, ws, we = KEYS[k], sa, ea
      elseif sb <= now_ms and now_ms < eb then
        key, ws, we = KEYS[k + 1], sb, eb
      else
        return redis.error_reply('RZSKEW ' .. c)
      end
      k = k + 2
      local used = 0
      local v = redis.call('GET', key)
      if v then
        used = tonumber(v)
        if not used then
          return bad('counter')
        end
      end
      if used + cost > limit then
        out[#out + 1] = {0, used, ws}
        return out
      end
      used = redis.call('INCRBY', key, int(cost))
      if not v then
        redis.call('PEXPIREAT', key, int(we + (we - ws)))
      end
      out[#out + 1] = {1, used, ws}
    elseif kind == 'b' then
      -- A counter covers its amount when its count plus the amount stays
      -- within the limit, and always covers 0. A new counter expires a
      -- window after its window closes.
      local n = tonumber(ARGV[a + 1])
      if not n or n < 1 or n ~= math.floor(n) then
        return bad('budget')
      end
      a = a + 2
      if not records then
        records, taken, adds, pending = {}, {}, {}, {}
      end
      local record = {key = KEYS[k], value = '', dies = 0}
      if taken[record.key] or redis.call('EXISTS', record.key) == 1 then
        return bad('reservation')
      end
      taken[record.key] = true
      records[#records + 1] = record
      k = k + 1
      local r = {1}
      for i = 1, n do
        local limit = tonumber(ARGV[a])
        local amount = tonumber(ARGV[a + 1])
        local sa = tonumber(ARGV[a + 2])
        local ea = tonumber(ARGV[a + 3])
        local sb = tonumber(ARGV[a + 4])
        local eb = tonumber(ARGV[a + 5])
        if not limit or not amount or not sa or not ea or not sb or not eb or limit < 0 or limit > MAX_COUNT or
            amount < 0 or amount ~= math.floor(amount) or ea <= sa or eb <= sb then
          return bad('budget')
        end
        a = a + 6
        local side, key, ws, we
        if sa <= now_ms and now_ms < ea then
          side, key, ws, we = 'a', KEYS[k], sa, ea
        elseif sb <= now_ms and now_ms < eb then
          side, key, ws, we = 'b', KEYS[k + 1], sb, eb
        else
          return redis.error_reply('RZSKEW ' .. c .. ' ' .. i)
        end
        k = k + 2
        local used = 0
        local v = redis.call('GET', key)
        if v then
          used = count(v)
          if not used then
            return bad('counter')
          end
        end
        local dies = we + (we - ws)
        adds[#adds + 1] = {key = key, amount = amount, dies = dies, fresh = not v and not pending[key]}
        local before = pending[key] or 0
        used = used + before
        pending[key] = before + amount
        if amount > 0 and used + amount > limit then
          r[1] = 0
        end
        r[#r + 1] = used
        r[#r + 1] = ws
        record.value = record.value .. side .. int(amount)
        if dies > record.dies then
          record.dies = dies
        end
      end
      out[#out + 1] = r
      if r[1] == 0 then
        return out
      end
    else
      return bad('kind')
    end
  end
  if not records then
    return out
  end
  -- A record is the first write of a budget, so a server out of memory
  -- refuses it before any counter moved.
  for i = 1, #records do
    local ttl = records[i].dies - now_ms
    if ttl > RESERVATION_TTL then
      ttl = RESERVATION_TTL
    end
    redis.call('SET', records[i].key, records[i].value, 'PX', int(ttl))
  end
  for i = 1, #adds do
    redis.call('INCRBY', adds[i].key, int(adds[i].amount))
    if adds[i].fresh then
      redis.call('PEXPIREAT', adds[i].key, int(adds[i].dies))
    end
  end
  return out
end

if op == 'r' then
  local units = tonumber(ARGV[2])
  if not units or units < 1 or units ~= math.floor(units) then
    return bad('units')
  end
  local v = redis.call('GET', KEYS[1])
  if not v then
    return 0
  end
  local n = tonumber(v)
  if not n then
    return bad('counter')
  end
  if n <= 0 then
    return 0
  end
  if units > n then
    units = n
  end
  redis.call('DECRBY', KEYS[1], int(units))
  return 1
end

if op == 't' then
  local record = redis.call('GET', KEYS[1])
  if not record then
    return 0
  end
  local n = 0
  local moved = {}
  local moves = {}
  for side, amount in string.gmatch(record, '([ab])(%d+)') do
    n = n + 1
    local held = count(amount)
    local charge = count(ARGV[n + 1] or '')
    if not held or not charge then
      return bad('settlement')
    end
    local key = KEYS[2 * n]
    if side == 'b' then
      key = KEYS[2 * n + 1]
    end
    local v = redis.call('GET', key)
    if v then
      local used = count(v)
      if not used then
        return bad('counter')
      end
      local to = used + (charge - held)
      if to < 0 then
        to = 0
      elseif to > MAX_COUNT then
        to = MAX_COUNT
      end
      if to ~= used then
        moved[#moved + 1] = key
        moves[#moves + 1] = int(to - used)
      end
    end
  end
  if n == 0 or n ~= #ARGV - 1 then
    return bad('settlement')
  end
  -- The deletion comes first: a server out of memory runs it, and a script
  -- that wrote may go on.
  redis.call('DEL', KEYS[1])
  for i = 1, #moved do
    redis.call('INCRBY', moved[i], moves[i])
  end
  return 1
end

if op == 'n' then
  local mode = ARGV[2]
  local token = ARGV[3]
  if not tokenok(token) then
    return bad('token')
  end
  if mode == 'c' then
    if redis.call('SET', KEYS[1], token, 'NX', 'PX', GENERATION_TTL) then
      return 1
    end
    return 0
  end
  if mode ~= 'h' and mode ~= 'v' then
    return bad('mode')
  end
  if redis.call('GET', KEYS[1]) ~= token then
    return 0
  end
  if mode == 'h' then
    redis.call('PEXPIRE', KEYS[1], GENERATION_TTL)
  end
  return 1
end

if op == 's' then
  local token = ARGV[2]
  local names = ARGV[3]
  local v = ARGV[4]
  local ttl = tonumber(ARGV[5])
  local delay = tonumber(ARGV[6])
  local entry = ARGV[7]
  if not ttl or ttl < 1 or not delay or delay < 0 or not entry or string.len(v) ~= DIGEST then
    return bad('store')
  end
  if redis.call('EXISTS', KEYS[2]) == 1 then
    return 0
  end
  redis.call('SET', KEYS[2], token, 'PX', '1000')
  local order = ''
  local held = redis.call('HGET', KEYS[1], 'n')
  if held == names then
    order = redis.call('HGET', KEYS[1], 'o') or ''
    ttl = extend(KEYS[1], ttl)
  elseif held then
    redis.call('DEL', KEYS[1])
  end
  order = drop(order, v) .. v
  while string.len(order) > MAX_ORDER do
    local old = string.sub(order, 1, DIGEST)
    order = string.sub(order, DIGEST + 1)
    redis.call('HDEL', KEYS[1], 't:' .. old, 'e:' .. old)
  end
  redis.call('HSET', KEYS[1], 'n', names, 'o', order, 't:' .. v, int(now_ms - delay), 'e:' .. v, entry)
  redis.call('PEXPIRE', KEYS[1], int(ttl))
  return 1
end

if op == 'f' then
  local v = ARGV[3]
  local entry = ARGV[4]
  local ttl = tonumber(ARGV[5])
  local delay = tonumber(ARGV[6])
  if not ttl or ttl < 0 or not delay or delay < 0 or not entry then
    return bad('refresh')
  end
  if redis.call('GET', KEYS[2]) ~= ARGV[2] then
    return 0
  end
  if redis.call('HEXISTS', KEYS[1], 'e:' .. v) == 0 then
    return 0
  end
  redis.call('HSET', KEYS[1], 'e:' .. v, entry, 't:' .. v, int(now_ms - delay))
  if ttl > 0 then
    redis.call('PEXPIRE', KEYS[1], int(extend(KEYS[1], ttl)))
  end
  return 1
end

if op == 'x' then
  local v = ARGV[3]
  if redis.call('GET', KEYS[2]) ~= ARGV[2] then
    return 0
  end
  if redis.call('HEXISTS', KEYS[1], 'e:' .. v) == 1 then
    redis.call('HDEL', KEYS[1], 't:' .. v, 'e:' .. v)
    redis.call('HSET', KEYS[1], 'o', drop(redis.call('HGET', KEYS[1], 'o') or '', v))
  end
  return 1
end

if op == 'i' then
  local token = ARGV[2]
  if not tokenok(token) then
    return bad('token')
  end
  redis.call('SET', KEYS[1], token, 'PX', GENERATION_TTL)
  return 1
end

if op == 'v' or op == 'w' then
  -- KEYS are the partition's Vector Set (v) or the entry's hash (w), the
  -- partition's order, and the principal's ledger and partitions. The order
  -- scores each entry, named <id>:<bytes>:<time>, by when it expires; the
  -- ledger counts the entries and bytes of the principal (n, b) and of each
  -- partition; the partitions are scored by when their keys expire.
  local field = ARGV[2]
  local id = ARGV[3]
  local ttl = count(ARGV[4] or '')
  local delay = count(ARGV[5] or '')
  local size = count(ARGV[6] or '')
  local max_partition = count(ARGV[7] or '')
  local max_principal = count(ARGV[8] or '')
  local max_bytes = count(ARGV[9] or '')
  local trim = count(ARGV[10] or '')
  local vector = ARGV[11]
  local payload = ARGV[12]
  if not ttl or ttl < 1 or not delay or not size or not max_partition or not max_principal or not max_bytes or
      not trim or not payload or op == 'w' and not ARGV[13] then
    return bad('entry')
  end
  if delay >= ttl then
    return LATE
  end
  local at = now_ms - delay

  -- Everything is read first, so that a store at a cap writes nothing. The
  -- ledger holds one field for each partition besides its own two; when it
  -- does not, one of the principal's two keys was lost and both start anew.
  local held = redis.call('HMGET', KEYS[3], 'n', 'b', field)
  local total = count(held[1] or '')
  local bytes = count(held[2] or '')
  local mine = held[3]
  local fields = redis.call('HLEN', KEYS[3])
  local parts = redis.call('ZCARD', KEYS[4])
  local broken = fields + parts > 0 and (fields ~= parts + 2 or not total or not bytes)
  local gone = {}
  if broken or fields == 0 then
    total, bytes, mine = 0, 0, false
  else
    gone = redis.call('ZRANGEBYSCORE', KEYS[4], '-inf', '(' .. int(now_ms), 'LIMIT', '0', int(trim))
  end
  for i = 1, #gone do
    local n, b = share(redis.call('HGET', KEYS[3], gone[i]))
    total = total - n
    bytes = bytes - b
    if gone[i] == field then
      mine = false
    end
  end

  -- A partition whose keys do not hold what the ledger counts lost some of
  -- them, and starts anew too.
  local entries, weight = share(mine)
  local ordered = redis.call('ZCARD', KEYS[2])
  local lives = redis.call('PTTL', KEYS[2])
  local elements = ordered
  if op == 'v' then
    elements = redis.call('VCARD', KEYS[1])
  end
  local lost = ordered ~= entries or elements ~= ordered
  if lost then
    total = total - entries
    bytes = bytes - weight
    entries, weight, lives = 0, 0, 0
  end

  -- The entry that this one replaces.
  local t, s
  if op == 'w' then
    local h = redis.call('HMGET', KEYS[1], 't', 's')
    t, s = h[1], h[2]
  elseif not lost then
    t, s = string.match(redis.call('VGETATTR', KEYS[1], id) or '', '^{"t":(%d+),"s":(%d+),')
  end
  t = count(t or '')
  s = count(s or '')
  if t and t > at then
    return KEPT
  end
  local old
  if t and s and not lost then
    old = id .. ':' .. int(s) .. ':' .. int(t)
    if not redis.call('ZSCORE', KEYS[2], old) then
      old = nil
    end
  end

  -- At most trim entries go: the expired ones, then those that were stored
  -- under a longer TTL and outlived this one. Others under a longer TTL take
  -- this one.
  local drops = {}
  local moves = {}
  local expired = 0
  if not lost then
    drops = redis.call('ZRANGEBYSCORE', KEYS[2], '-inf', '(' .. int(now_ms), 'LIMIT', '0', int(trim))
    expired = #drops
    local long = redis.call('ZRANGEBYSCORE', KEYS[2], '(' .. int(now_ms + ttl), '+inf', 'LIMIT', '0', int(trim - expired))
    for i = 1, #long do
      local dies = tonumber(string.match(long[i], ':(%d+)$')) + ttl
      if dies < now_ms then
        drops[#drops + 1] = long[i]
      elseif dies <= now_ms + ttl and string.match(long[i], '^%x+') ~= id then
        moves[#moves + 1] = {name = long[i], dies = dies}
      end
    end
  end
  local freed = #drops
  local freed_bytes = 0
  for i = 1, #drops do
    freed_bytes = freed_bytes + tonumber(string.match(drops[i], ':(%d+):'))
    if drops[i] == old then
      old = nil
    end
  end
  if old then
    freed = freed + 1
    freed_bytes = freed_bytes + s
  end
  entries = entries - freed + 1
  weight = weight - freed_bytes + size
  total = total - freed + 1
  bytes = bytes - freed_bytes + size
  if entries > max_partition then
    return PARTITION_FULL
  end
  if total > max_principal then
    return PRINCIPAL_FULL
  end
  if bytes > max_bytes then
    return PRINCIPAL_BYTES
  end

  -- The entry is the first write, so a server out of memory refuses it
  -- before anything changed; only keys of a lost partition go before it.
  local expires = now_ms + math.max(ttl, lives)
  if lost and ordered > 0 then
    redis.call('UNLINK', KEYS[2])
  end
  if op == 'v' then
    if lost and elements > 0 then
      redis.call('UNLINK', KEYS[1])
    end
    redis.call('VADD', KEYS[1], 'FP32', vector, id, 'NOQUANT', 'EF', '100', 'SETATTR',
      '{"t":' .. int(at) .. ',"s":' .. int(size) .. ',"v":"' .. payload .. '"}', 'M', '16')
    redis.call('PEXPIREAT', KEYS[1], int(expires))
  else
    redis.call('HSET', KEYS[1], 'v', vector, 'p', ARGV[13], 't', int(at), 's', int(size), 'e', payload)
    redis.call('PEXPIREAT', KEYS[1], int(at + ttl))
  end
  -- An expired hash is gone by its own expiry, and its name may stand for a
  -- later entry with the same vector.
  local prefix = string.sub(KEYS[1], 1, -string.len(id) - 1)
  for i = 1, #drops do
    local name = string.match(drops[i], '^%x+')
    if name ~= id then
      if op == 'v' then
        redis.call('VREM', KEYS[1], name)
      elseif i > expired then
        redis.call('UNLINK', prefix .. name)
      end
    end
    redis.call('ZREM', KEYS[2], drops[i])
  end
  for i = 1, #moves do
    if op == 'w' then
      redis.call('PEXPIREAT', prefix .. string.match(moves[i].name, '^%x+'), int(moves[i].dies))
    end
    redis.call('ZADD', KEYS[2], int(moves[i].dies), moves[i].name)
  end
  if old then
    redis.call('ZREM', KEYS[2], old)
  end
  redis.call('ZADD', KEYS[2], int(at + ttl), id .. ':' .. int(size) .. ':' .. int(at))
  redis.call('PEXPIREAT', KEYS[2], int(expires))
  if broken then
    redis.call('DEL', KEYS[3], KEYS[4])
  end
  redis.call('HSET', KEYS[3], 'n', int(total), 'b', int(bytes), field, int(entries) .. ':' .. int(weight))
  redis.call('ZADD', KEYS[4], int(expires), field)
  for i = 1, #gone do
    if gone[i] ~= field then
      redis.call('HDEL', KEYS[3], gone[i])
      redis.call('ZREM', KEYS[4], gone[i])
    end
  end
  -- The ledger lives as long as the longest-lived partition it counts.
  if redis.call('PTTL', KEYS[3]) < expires - now_ms then
    redis.call('PEXPIREAT', KEYS[3], int(expires))
    redis.call('PEXPIREAT', KEYS[4], int(expires))
  end
  return STORED
end

return bad('operation')
