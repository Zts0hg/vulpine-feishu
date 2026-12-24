.PHONY: build fixture test
GOOS ?= $(shell go env GOOS)
BOT := bot$(if $(filter windows,$(GOOS)),.exe)

build: package_dir := dist
build: build_flags := -trimpath
fixture: package_dir := dist-fixture
fixture: build_flags := -tags fixture
build fixture:
	mkdir -p $(package_dir)
	go build $(build_flags) -o $(package_dir)/$(BOT) .
	sed 's|"\./bot"|"./$(BOT)"|' vulpine-package.json > $(package_dir)/vulpine-package.json
	rm -f $(package_dir)/$(filter-out $(BOT),bot bot.exe)

test:
	go test ./...
	go test -tags fixture ./...
