local abuse = require("abuse")
local bot_scan = require("abuse_bot_scan")

-- The log phase runs this, so the response status is known. A blocked client and a refusal of the throttle do not count.
if ngx.ctx.is_throttle_rejected or abuse.is_blocked() then
	return
end

-- A scanner path counts only with a 4xx, so the visitors of a site that serves the path never count.
-- Any page can make a browser request a scanner path, so a request from a page does not count. Browsers send
-- Sec-Fetch-Site with each request, and "none" when the user typed the address. Scanners do not send it.
-- A 5xx counts only when the site VM sent its headers. A gateway error, a timeout and the waking page do not count.
-- nginx logs 499 when the client closes the request before the response. A browser does this for each pending asset
-- when the user reloads or leaves a page, so a 499 is not an error of the client and does not count.
local status = ngx.status
local fetch_site = ngx.var.http_sec_fetch_site
if status >= 200 and status < 300 then
	abuse.count("2xx")
elseif status >= 400 and status < 500 and status ~= 499 then
	abuse.count("4xx")
	if bot_scan.is_scanner_path() and (fetch_site == nil or fetch_site == "cross-site") then
		abuse.count("bot_scan")
	end
elseif status >= 500 and ngx.var.upstream_status == tostring(status) and tonumber(ngx.var.upstream_header_time) then
	abuse.count("5xx")
end
