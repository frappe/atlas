local SCANNER_PATHS = {
	-- WordPress paths are not here, because a VM can run WordPress.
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

function bot_scan.is_scanner_path()
	-- nginx answers a malformed request line with 400 before it parses the URI.
	local uri = ngx.var.uri
	if not uri then
		return false
	end

	local path = uri:lower()
	for _, scanner_path in ipairs(SCANNER_PATHS) do
		if path:find(scanner_path, 1, true) then
			return true
		end
	end
	return false
end

return bot_scan
