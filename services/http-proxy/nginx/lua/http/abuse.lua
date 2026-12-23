local cjson = require("cjson.safe")
local limit_req = require("resty.limit.req")
local persist = require("persist")

local TICK_SECONDS = 10
-- A count of a tick that roll() missed expires.
local COUNT_TTL_SECONDS = 4 * TICK_SECONDS
-- The kinds that lead to a block. An unblock deletes their counts.
local FORGOTTEN_KINDS = { ["4xx"] = true, ["5xx"] = true, bot_scan = true }
-- Two minutes of buckets, so a late poll from the control daemon still finds every tick.
local BUCKET_TTL_SECONDS = 120
-- A throttled client goes through a leaky bucket of 20 requests a second with a burst of 40.
local THROTTLE_SECONDS = 600
local THROTTLE_RATE = 20
local THROTTLE_BURST = 40

local blocked = ngx.shared.abuse_blocked
local throttled = ngx.shared.abuse_throttled
local limiter = assert(limit_req.new("abuse_throttle_limiter", THROTTLE_RATE, THROTTLE_BURST))
local counts = ngx.shared.abuse_counts
local buckets = ngx.shared.abuse_buckets

local abuse = {}

local full_counts_warning_tick

-- A full dictionary removes the least recently used entries to save a new one.
local function save_bucket(key, value, ttl)
	local ok, err, forcible = buckets:set(key, value, ttl)
	if not ok or forcible then
		ngx.log(ngx.WARN, "abuse: the buckets dictionary is full, a bucket is lost: ", err or "older buckets were removed")
	end
end

abuse.blocks = persist.new(blocked, "/var/lib/nginx/blocked.json")

-- One IPv6 client usually holds a complete /64, so the key covers the prefix.
function abuse.get_client_key()
	local address = ngx.var.binary_remote_addr
	if #address == 4 then
		return ngx.var.remote_addr
	end

	local hextets = {}
	for index = 1, 4 do
		local high, low = address:byte(index * 2 - 1, index * 2)
		hextets[index] = string.format("%x", high * 256 + low)
	end
	return table.concat(hextets, ":") .. "::/64"
end

function abuse.is_blocked()
	return blocked:get(abuse.get_client_key()) ~= nil
end

function abuse.reject()
	ngx.status = ngx.HTTP_FORBIDDEN
	ngx.header["Content-Type"] = "text/plain; charset=utf-8"
	ngx.print("Blocked. Contact support.\n")
	return ngx.exit(ngx.HTTP_FORBIDDEN)
end

-- The control daemon replicates each block to every node and writes blocked.json.
function abuse.block(key, reason)
	local ok, err, forcible = blocked:set(key, reason)
	if not ok then
		return false, err
	end
	if forcible then
		ngx.log(ngx.WARN, "abuse: the blocked dictionary is full, an older block was removed")
	end
	return true
end

function abuse.unblock(key)
	blocked:delete(key)
	abuse.forget(key)
end

-- Replace all blocks with a cluster snapshot. A full dictionary drops the oldest blocks, like a new block does,
-- so a snapshot that is larger than the dictionary still installs.
function abuse.replace_blocks(desired)
	local removed = {}
	for _, key in ipairs(blocked:get_keys(0)) do
		if desired[key] == nil then
			blocked:delete(key)
			removed[#removed + 1] = key
		end
	end
	abuse.forget_many(removed)

	for key, reason in pairs(desired) do
		local ok, err = abuse.block(key, reason)
		if not ok then
			return false, err
		end
	end
	return true
end

function abuse.forget(key)
	abuse.forget_many({ key })
end

-- A count key expires after COUNT_TTL_SECONDS, so only the latest ticks can hold one.
local function forget_counts(keys)
	ngx.update_time()
	local current_tick = math.floor(ngx.now() / TICK_SECONDS)
	for _, key in ipairs(keys) do
		for offset = 0, COUNT_TTL_SECONDS / TICK_SECONDS do
			for kind in pairs(FORGOTTEN_KINDS) do
				counts:delete((current_tick - offset) .. "|" .. kind .. "|" .. key)
			end
		end
	end
end

-- Each bucket entry of a block kind is decoded and encoded once for all the clients.
local function forget_in_buckets(forgotten)
	for _, key in ipairs(buckets:get_keys(0)) do
		if FORGOTTEN_KINDS[key:match("^%d+|(.+)$")] then
			local clients = cjson.decode(buckets:get(key) or "{}") or {}
			local is_changed = false
			for client in pairs(clients) do
				if forgotten[client] then
					clients[client] = nil
					is_changed = true
				end
			end

			local ttl = buckets:ttl(key)
			if is_changed and ttl and ttl > 0 then
				save_bucket(key, cjson.encode(clients), ttl)
			end
		end
	end
end

-- Remove the events of clients from the counts and the buckets, so the control daemon does not block them again
-- for events from before their block. An empty bucket stays, because the daemon replaces only the ticks it gets.
function abuse.forget_many(keys)
	if #keys == 0 then
		return
	end

	local forgotten = {}
	for _, key in ipairs(keys) do
		forgotten[key] = true
	end
	forget_counts(keys)
	forget_in_buckets(forgotten)
end

function abuse.is_throttled()
	return throttled:get(abuse.get_client_key()) ~= nil
end

-- Delay a request inside the burst, and refuse a request past it.
function abuse.limit()
	local delay, err = limiter:incoming(abuse.get_client_key(), true)
	if delay then
		if delay > 0 then
			ngx.sleep(delay)
		end
		return
	end
	if err ~= "rejected" then
		ngx.log(ngx.ERR, "abuse: cannot limit the client: ", err)
		return
	end
	ngx.ctx.is_throttle_rejected = true
	ngx.status = ngx.HTTP_TOO_MANY_REQUESTS
	ngx.header["Retry-After"] = "1"
	ngx.header["Content-Type"] = "text/plain; charset=utf-8"
	ngx.print("Too many requests.\n")
	return ngx.exit(ngx.HTTP_TOO_MANY_REQUESTS)
end

-- The throttle ends after THROTTLE_SECONDS. The control daemon throttles the client again if it passes the limit again.
function abuse.throttle(key)
	return throttled:set(key, ngx.time() + THROTTLE_SECONDS, THROTTLE_SECONDS)
end

function abuse.unthrottle(key)
	throttled:delete(key)
end

-- Return {client = time the throttle ends}.
function abuse.get_throttles()
	local result = {}
	for _, key in ipairs(throttled:get_keys(0)) do
		result[key] = throttled:get(key)
	end
	return result
end

-- Count one event of a kind, such as "bot_scan", for the client in the key of the current tick.
-- The control daemon decides on a block or a throttle.
function abuse.count(kind)
	local tick = math.floor(ngx.now() / TICK_SECONDS)
	local _, err, forcible = counts:incr(tick .. "|" .. kind .. "|" .. abuse.get_client_key(), 1, 0, COUNT_TTL_SECONDS)
	-- Each worker warns once a tick, so a full dictionary does not fill the log.
	if (err or forcible) and tick ~= full_counts_warning_tick then
		full_counts_warning_tick = tick
		ngx.log(ngx.WARN, "abuse: the counts dictionary is full, counts are lost: ", err or "older counts were removed")
	end
end

-- Move the counts of the tick before the last one into its bucket, then wait for the next tick boundary.
-- No worker counts into that tick any more, so a worker with a late clock cannot lose an event.
function abuse.roll(premature)
	if premature then
		return
	end
	ngx.update_time()
	ngx.timer.at(TICK_SECONDS - ngx.now() % TICK_SECONDS, abuse.roll)

	local tick = math.floor(ngx.now() / TICK_SECONDS) - 2
	-- ngx.timer.at rounds the delay down to a millisecond, so a timer can fire just before the boundary and see
	-- the tick that it rolled last time. A second roll of that tick would replace its bucket with an empty one.
	if buckets:get(tick) then
		return
	end
	local prefix = tick .. "|"
	local bucket = {}
	for _, key in ipairs(counts:get_keys(0)) do
		if key:sub(1, #prefix) == prefix then
			local count = counts:get(key)
			counts:delete(key)
			if count then
				local kind, client = key:sub(#prefix + 1):match("^([^|]+)|(.+)$")
				bucket[kind] = bucket[kind] or {}
				bucket[kind][client] = count
			end
		end
	end

	-- Each kind has its own entry, so forget_many() does not decode the large 2xx counts. The tick entry goes
	-- last, so get_buckets() never returns a tick without all of its kinds.
	for kind, clients in pairs(bucket) do
		save_bucket(prefix .. kind, cjson.encode(clients), BUCKET_TTL_SECONDS)
	end
	save_bucket(tostring(tick), true, BUCKET_TTL_SECONDS)
end

-- One worker rolls the counts, so each tick has one bucket.
function abuse.start()
	if ngx.worker.id() == 0 then
		ngx.timer.at(TICK_SECONDS - ngx.now() % TICK_SECONDS, abuse.roll)
	end
end

-- Return [{tick, counts = {kind = {client = count}}}], oldest first. With since, return only the later ticks.
function abuse.get_buckets(since)
	local result = setmetatable({}, cjson.array_mt)
	local keys = buckets:get_keys(0)
	local by_tick = {}
	for _, key in ipairs(keys) do
		if not key:find("|", 1, true) and tonumber(key) > (since or -1) then
			by_tick[key] = { tick = tonumber(key), counts = {} }
			result[#result + 1] = by_tick[key]
		end
	end
	for _, key in ipairs(keys) do
		local tick, kind = key:match("^(%d+)|(.+)$")
		if tick and by_tick[tick] then
			by_tick[tick].counts[kind] = cjson.decode(buckets:get(key) or "{}")
		end
	end
	table.sort(result, function(first, second)
		return first.tick < second.tick
	end)
	return result
end

return abuse
