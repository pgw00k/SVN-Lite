# SQLite driver

- Documentation: https://pkg.go.dev/modernc.org/sqlite
- Module: `modernc.org/sqlite`
- Pinned version: `v1.34.5`
- Import: `_ "modernc.org/sqlite"`
- Driver name used by `database/sql`: `sqlite`

Build:

```powershell
go env -w GOPROXY=https://proxy.golang.org,direct
go mod download
go mod tidy
go test ./...
go build -o svn-lite.exe ./cmd/svn-lite
```

For networks that cannot reach proxy.golang.org, configure an accessible Go module proxy such as `https://goproxy.cn,direct`, subject to your organization's network policy.

`pkg.go.dev` hosts package documentation; it is not a Go module download endpoint. Go resolves the module and its transitive dependencies through GOPROXY.
