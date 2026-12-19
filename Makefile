.PHONY: check verify test build fmt-check

check:
	bash scripts/check.sh

verify:
	bash scripts/verify.sh

test:
	go test -count=1 -p 1 -timeout 900s ./...

build:
	go build ./...

fmt-check:
	@out=$$(gofmt -l .) || exit 1; if [ -n "$$out" ]; then echo "$$out"; exit 1; fi; echo "gofmt: 无未格式化文件"
