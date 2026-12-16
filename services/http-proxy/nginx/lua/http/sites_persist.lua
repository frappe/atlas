return require("persist").new(ngx.shared.sites, "/var/lib/nginx/map.json", {
	meta = ngx.shared.meta,
	last_dump_key = "last_dump",
	count_key = "sites_count",
})
