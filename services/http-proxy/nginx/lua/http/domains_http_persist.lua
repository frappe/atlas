return require("persist").new(ngx.shared.domains_http, "/var/lib/nginx/domains-http-map.json", {
	meta = ngx.shared.meta,
	last_dump_key = "domains_http_last_dump",
	count_key = "domains_http_count",
})
