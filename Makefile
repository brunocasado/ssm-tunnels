APP_NAME ?= ssm-tunnels
INSTALL_DIR ?= $(HOME)/bin
GO ?= go

.PHONY: build install uninstall check-go bootstrap

check-go:
	@command -v $(GO) >/dev/null 2>&1 || (echo "Go not found. Install Go 1.25+ and re-run." && exit 1)

build: check-go
	@mkdir -p bin
	$(GO) build -o bin/$(APP_NAME) .

install: check-go
	@mkdir -p $(INSTALL_DIR)
	$(GO) build -o $(INSTALL_DIR)/$(APP_NAME) .
	@if ! echo "$$PATH" | tr ':' '\n' | grep -qx "$(INSTALL_DIR)"; then \
		echo "Note: $(INSTALL_DIR) not in PATH. Add to your shell:"; \
		echo "  export PATH=\"$(INSTALL_DIR):$$PATH\""; \
	fi

uninstall:
	@rm -f $(INSTALL_DIR)/$(APP_NAME)

bootstrap:
	@if command -v $(GO) >/dev/null 2>&1; then \
		echo "Go already installed."; \
	elif [ "$(shell uname -s)" = "Darwin" ] && command -v brew >/dev/null 2>&1; then \
		echo "Installing Go via Homebrew..."; \
		brew install go; \
	else \
		echo "Go not found. Install Go 1.25+ manually."; \
		exit 1; \
	fi
	@$(MAKE) install
