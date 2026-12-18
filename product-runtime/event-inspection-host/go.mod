module github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host

go 1.26.12

require (
	github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope v0.0.0
	github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection v0.0.0
	github.com/tobianahillel-afk/cmdr/product-runtime/event-search v0.0.0
)

replace (
	github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope => ../context-envelope
	github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection => ../event-inspection
	github.com/tobianahillel-afk/cmdr/product-runtime/event-search => ../event-search
)
