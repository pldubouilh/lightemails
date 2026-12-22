# sqlite_fts5 turns on SQLite's full-text search, used by the mail archive.
build:
	go build -tags sqlite_fts5 -trimpath -ldflags='-s -w' -o lightemails .

test:
	go vet -tags sqlite_fts5 ./...
	go test -tags sqlite_fts5 -count=1 ./...

.PHONY: build test
