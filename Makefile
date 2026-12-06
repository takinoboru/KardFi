.PHONY: build build-windows test clean

build:
	go build -trimpath -o kardfi ./cmd/kardfi

build-windows:
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -o dist/kardfi-windows-amd64.exe ./cmd/kardfi

test:
	go test ./internal/...

clean:
	rm -rf kardfi kardfi.exe dist
