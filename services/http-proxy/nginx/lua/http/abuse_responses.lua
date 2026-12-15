local abuse = require("abuse")

-- The log phase runs this, so the response status is known. A blocked client and a refusal of the throttle do not count.
if ngx.ctx.is_throttle_rejected or abuse.is_blocked() then
	return
end

-- A 5xx counts only when the site VM sent it, not for the gateway errors and the waking page of the proxy.
local status = ngx.status
if status >= 200 and status < 300 then
	abuse.count("2xx")
elseif status >= 400 and status < 500 then
	abuse.count("4xx")
elseif status >= 500 and ngx.var.upstream_status == tostring(status) then
	abuse.count("5xx")
end
