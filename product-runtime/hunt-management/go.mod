module github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management

go 1.26.12

require (
	github.com/tobianahillel-afk/cmdr/product-runtime/event-search v0.0.0
	github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets v0.0.0
)

replace (
	github.com/tobianahillel-afk/cmdr/product-runtime/event-search => ../event-search
	github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets => ../saved-query-assets
)
