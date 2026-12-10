local pages = require("pages")

local CONTROL_DAEMON_ADDRESS = "127.0.0.1:9000"
local RETRY_AFTER_SECONDS = "3"

-- nginx writes "-" when it never connected to the VM. A VM that connected and then
-- failed or timed out is slow or broken, so it keeps the nginx error.
if ngx.var.upstream_connect_time ~= "-" or ngx.var.upstream_addr == CONTROL_DAEMON_ADDRESS then
	return ngx.exit(tonumber(ngx.var.upstream_status) or ngx.HTTP_BAD_GATEWAY)
end

ngx.header["Retry-After"] = RETRY_AFTER_SECONDS
ngx.header["Cache-Control"] = "no-store"
-- The waking page polls until a response comes without this header.
ngx.header["X-Atlas-Waking"] = "1"

local method = ngx.req.get_method()
local accept = ngx.var.http_accept or ""
if (method == "GET" or method == "HEAD") and accept:find("text/html", 1, true) then
	return pages.serve("waking", ngx.HTTP_SERVICE_UNAVAILABLE)
end

ngx.status = ngx.HTTP_SERVICE_UNAVAILABLE
ngx.header["Content-Type"] = "text/plain; charset=utf-8"
ngx.print("The virtual machine is waking up.\n")
return ngx.exit(ngx.HTTP_SERVICE_UNAVAILABLE)
