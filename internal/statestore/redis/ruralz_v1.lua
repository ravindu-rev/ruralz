-- Copyright 2026 Revington
-- SPDX-License-Identifier: Apache-2.0

-- ruralz_v1.lua is the script library of the redis State Store driver,
-- State Store layout version 1
-- (docs/architecture/11-scalability-and-distributed-state.md "State client
-- and RZ-STS error codes"). Nodes load it with SCRIPT LOAD at connect,
-- reconnect and failover, and run it only with EVALSHA. ARGV[1] names the
-- operation; every key it touches is in KEYS and shares one hash slot.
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

-- count returns the number of a Token Budget counter, amount or charge: a
-- whole number of at most MAX_COUNT, written as INCRBY takes it; nil for
-- any other text.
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

return bad('operation')
