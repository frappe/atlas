local cjson = require("cjson.safe")

local persist = {}

-- Save one shared dictionary to a JSON file. options.meta with options.last_dump_key records the time of
-- the last save, and options.count_key records the number of entries after a load.
function persist.new(dict, path, options)
	options = options or {}
	local store = {}

	-- Sort keys so the controller and proxy produce the same file bytes.
	function store.serialize()
		local keys = dict:get_keys(0)
		table.sort(keys)
		if #keys == 0 then
			return "{}\n"
		end
		local parts = {}
		for index, key in ipairs(keys) do
			parts[index] = "  " .. cjson.encode(key) .. ": " .. cjson.encode(dict:get(key))
		end
		return "{\n" .. table.concat(parts, ",\n") .. "\n}\n"
	end

	function store.dump()
		local file, err = io.open(path .. ".tmp", "w")
		if not file then
			ngx.log(ngx.ERR, "persist: cannot open ", path, ".tmp: ", err)
			return false
		end
		file:write(store.serialize())
		file:close()
		local ok, rename_err = os.rename(path .. ".tmp", path)
		if not ok then
			ngx.log(ngx.ERR, "persist: cannot rename ", path, ": ", rename_err)
			return false
		end
		if options.last_dump_key then
			options.meta:set(options.last_dump_key, ngx.now())
		end
		return true
	end

	function store.last_dump()
		return options.last_dump_key and options.meta:get(options.last_dump_key)
	end

	function store.load()
		local file = io.open(path, "r")
		if not file then
			return
		end
		local values = cjson.decode(file:read("*a"))
		file:close()
		if type(values) ~= "table" then
			return ngx.log(ngx.ERR, "persist: ", path, " is not an object; ignoring")
		end
		local count = 0
		for key, value in pairs(values) do
			dict:set(key, value)
			count = count + 1
		end
		if options.count_key then
			options.meta:set(options.count_key, count)
		end
	end

	return store
end

return persist
