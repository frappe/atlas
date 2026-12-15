local limit_req = require("resty.limit.req")
local persist = require("persist")

-- A throttled client goes through a leaky bucket of 20 requests a second with a burst of 40.
local THROTTLE_SECONDS = 600
local THROTTLE_RATE = 20
local THROTTLE_BURST = 40

local blocked = ngx.shared.abuse_blocked
local throttled = ngx.shared.abuse_throttled
local limiter = assert(limit_req.new("abuse_throttle_limiter", THROTTLE_RATE, THROTTLE_BURST))

local abuse = {}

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

return abuse
