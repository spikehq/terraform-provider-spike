default: fmt vet test

build:
	go build -v ./...

install: build
	go install -v ./...

fmt:
	gofmt -s -w -e .

vet:
	go vet ./...

# Fake-API tests: run the real terraform binary against an in-memory Spike.
test:
	go test -count=1 -timeout=15m -parallel=4 ./...

# Live acceptance tests against a real Spike API (use a local or staging stack):
#   SPIKE_API_KEY=... SPIKE_TEAM_ID=... SPIKE_API_URL=http://localhost:2222 make testacc
testacc:
	TF_ACC=1 go test -count=1 -timeout 60m -run '^TestAcc' ./...

# Regenerate docs/ from the schemas and examples/.
generate:
	cd tools; go generate ./...

.PHONY: default build install fmt vet test testacc generate
