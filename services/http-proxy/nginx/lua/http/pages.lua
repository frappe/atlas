
local ROOT = "/usr/share/nginx/html/"

local FALLBACK = {
	not_found = "Site not found.\n",
	domain_unconfigured = "Domain not configured.\n",
	waking = "The virtual machine is waking up.\n",
	site_closed = "This site is closed.\n",
	site_deleted = "This site was deleted.\n",
}

-- Site map values that are not VM addresses. The proxy answers these sites itself, so a
-- closed or deleted site never wakes a VM.
local SITE_STATES = {
	["-"] = { page = "not_found", status = ngx.HTTP_SERVICE_UNAVAILABLE },
	closed = { page = "site_closed", status = ngx.HTTP_SERVICE_UNAVAILABLE },
	deleted = { page = "site_deleted", status = ngx.HTTP_GONE },
}

local cache = {}

local pages = {}
-- Cache each page after its first read so misses do not hit disk repeatedly.

function pages.serve(name, status)
	local body = cache[name]
	if not body then
		local f = io.open(ROOT .. name .. ".html", "r")
		if f then
			body = f:read("*a")
			f:close()
		else
			body = FALLBACK[name]
		end
		cache[name] = body
	end
	ngx.status = status
	ngx.header["Content-Type"] = "text/html; charset=utf-8"
	ngx.print(body)
	return ngx.exit(status)
end

-- Serve the page of a site map value that is not an address. Returns nothing for an address.
function pages.serve_site_state(address)
	local state = SITE_STATES[address]
	if state then
		return pages.serve(state.page, state.status)
	end
end

function pages.is_site_state(address)
	return SITE_STATES[address] ~= nil
end

return pages
