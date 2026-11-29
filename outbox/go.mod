module github.com/Octophyn/graft/outbox

go 1.27.4

require (
	github.com/Octophyn/graft v0.0.0
	github.com/Octophyn/graft/db v0.0.0
	github.com/Octophyn/graft/messaging v0.0.0
	github.com/go-sql-driver/mysql v1.10.1
	modernc.org/sqlite v1.61.0
)

require (
	filippo.io/edwards25519 v1.2.0 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/sys v0.49.0 // indirect
	modernc.org/libc v1.79.0 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
)

replace (
	github.com/Octophyn/graft => ../
	github.com/Octophyn/graft/db => ../db
	github.com/Octophyn/graft/messaging => ../messaging
)
