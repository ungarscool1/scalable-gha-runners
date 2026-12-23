.PHONY: build runner-bundles
build: runner-bundles

runner-bundles: build/microvms/github.zip build/microvms/gitea.zip

build/microvms/runner: go.mod go.sum $(wildcard cmd/runner/*.go internal/runnerapi/*.go)
	mkdir -p build/microvms
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -buildvcs=false -trimpath -ldflags="-s -w" -o $@ ./cmd/runner

build/microvms/%.zip: build/microvms/runner runners/Dockerfile runners/entrypoint.sh runners/job-started.sh runners/sudo
	mkdir -p build/microvms/$*
	cp runners/Dockerfile runners/entrypoint.sh runners/job-started.sh runners/sudo build/microvms/runner build/microvms/$*/
	printf '\nFROM %s\nCOPY runner /usr/local/bin/runner\nENTRYPOINT ["/usr/local/bin/runner"]\n' '$*' >> build/microvms/$*/Dockerfile
	touch -t 200001010000 build/microvms/$*/Dockerfile build/microvms/$*/*.sh build/microvms/$*/sudo build/microvms/$*/runner
	zip -j -X $@ build/microvms/$*/Dockerfile build/microvms/$*/entrypoint.sh build/microvms/$*/job-started.sh build/microvms/$*/sudo build/microvms/$*/runner
