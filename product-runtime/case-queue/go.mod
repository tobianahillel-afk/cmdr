module github.com/tobianahillel-afk/cmdr/product-runtime/case-queue

go 1.26.12

require (
	github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection v0.0.0
	github.com/tobianahillel-afk/cmdr/product-runtime/event-search v0.0.0
	github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management v0.0.0
	github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets v0.0.0 // indirect
)

replace github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection => ../event-inspection

replace github.com/tobianahillel-afk/cmdr/product-runtime/event-search => ../event-search

replace github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management => ../hunt-management

replace github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets => ../saved-query-assets
