OUTPUT_DIRECTORY := dist

.PHONY: build clean

# Only the Atlas VM runs these programs, and it is an amd64 machine.
build:
	mkdir -p $(OUTPUT_DIRECTORY)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags="-s -w" -o $(OUTPUT_DIRECTORY)/ ./cmd/...

clean:
	rm -rf $(OUTPUT_DIRECTORY)
