local abuse = require("abuse")

-- No site serves these paths on purpose. WordPress paths are not here because a VM can run WordPress.
local SCANNER_PATHS = {
	"/admin",
	"/.env",
	"/.git/",
	"/.svn/",
	"/.hg/",
	"/.aws/",
	"/.ssh/",
	"/.docker/",
	"/.vscode/sftp.json",
	"/vendor/phpunit/",
	"/phpinfo.php",
	"/cgi-bin/",
	"/xmlrpc.php",
}

local bot_scan = {}

function bot_scan.record()
	local path = ngx.var.uri:lower()
	for _, scanner_path in ipairs(SCANNER_PATHS) do
		if path:find(scanner_path, 1, true) then
			return abuse.count("bot_scan")
		end
	end
end

return bot_scan
