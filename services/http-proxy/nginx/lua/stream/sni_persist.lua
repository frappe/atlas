local cjson = require("cjson.safe")

local MAP_PATH = "/var/lib/nginx/sni-map.json"
local persist = {}

-- The control daemon writes the file with plain addresses.
function persist.normalize_backend(address)
	if address:sub(1, 1) == "[" then
		if address:match("%]:%d+$") then
			return address
		end
		return address .. ":443"
	end
	return "[" .. address .. "]:443"
end

function persist.load()
	local f = io.open(MAP_PATH, "r")
	if not f then
		return
	end
	local body = f:read("*a")
	f:close()
	local map = cjson.decode(body)
	if type(map) ~= "table" then
		ngx.log(ngx.ERR, "sni_persist: sni-map.json is not an object; ignoring")
		return
	end
	for domain, backend in pairs(map) do
		ngx.shared.domains:set(domain, persist.normalize_backend(backend))
	end
end

return persist
