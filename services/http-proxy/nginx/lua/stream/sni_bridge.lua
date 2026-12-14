local cjson = require("cjson.safe")
local sni_persist = require("sni_persist")

local domains = ngx.shared.domains

-- HTTP admin updates use this short private line protocol to reach stream{}.
local function valid_address(address)
	return type(address) == "string" and address ~= ""
end

local function replace_map(desired)
	for key, address in pairs(desired) do
		if type(key) ~= "string" or not valid_address(address) then
			return nil, "error: body must be an object of domain->address strings"
		end
	end
	local stale = {}
	for _, key in ipairs(domains:get_keys(0)) do
		if desired[key] == nil then
			stale[#stale + 1] = key
		end
	end
	local function delete_stale()
		for _, key in ipairs(stale) do
			domains:delete(key)
		end
		stale = {}
	end

	-- Add before delete, so a reader never sees fewer routes than the old or the new map has.
	-- A full dictionary deletes the stale keys first to make room.
	for key, address in pairs(desired) do
		local backend = sni_persist.normalize_backend(address)
		-- safe_set fails when the dictionary is full. set would drop other routes.
		local ok, err = domains:safe_set(key, backend)
		if not ok and err == "no memory" and #stale > 0 then
			delete_stale()
			ok, err = domains:safe_set(key, backend)
		end
		if not ok then
			return nil, "full: " .. err
		end
	end
	delete_stale()
	return true
end

local function read_json(socket)
	local line, err = socket:receive("*l")
	if not line then
		return nil, err
	end
	local value, decode_error = cjson.decode(line)
	if not value then
		return nil, decode_error or "invalid JSON"
	end
	return value
end

local socket = assert(ngx.req.socket())
socket:settimeouts(5000, 5000, 5000)
local command, err = socket:receive("*l")
if not command then
	ngx.log(ngx.ERR, "sni_bridge: command read failed: ", err)
	return ngx.exit(ngx.ERROR)
end

local payload, payload_error = read_json(socket)
if type(payload) ~= "table" then
	ngx.print("error: ", payload_error or "body must be a JSON object\n")
	return
end

if command == "SYNC" then
	local ok, replace_error = replace_map(payload)
	if not ok then
		ngx.print(replace_error, "\n")
		return
	end
elseif command == "PATCH" then
	if type(payload.key) ~= "string" or not valid_address(payload.address) then
		ngx.print("error: body must contain string key and address\n")
		return
	end
	local ok, set_error = domains:safe_set(payload.key, sni_persist.normalize_backend(payload.address))
	if not ok then
		ngx.print("full: ", set_error, "\n")
		return
	end
elseif command == "DELETE" then
	if type(payload.key) ~= "string" then
		ngx.print("error: body must contain a string key\n")
		return
	end
	domains:delete(payload.key)
else
	ngx.print("error: unknown command\n")
	return
end

ngx.print("ok\n")
