# Copyright (C) 2026 Joseph Cumines
#
# This program is free software: you can redistribute it and/or modify
# it under the terms of the GNU General Public License as published by
# the Free Software Foundation, either version 3 of the License, or
# (at your option) any later version.
#
# This program is distributed in the hope that it will be useful,
# but WITHOUT ANY WARRANTY; without even the implied warranty of
# MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
# GNU General Public License for more details.
#
# You should have received a copy of the GNU General Public License
# along with this program.  If not, see <https://www.gnu.org/licenses/>.

# Project-specific GNU Make configuration and Docker/integration targets.

# Require GNU Make 4.0+ (on macOS, install via Homebrew and run gmake).
ifneq ($(filter 0 1 2 3,$(firstword $(subst ., ,$(MAKE_VERSION)))),)
$(error This Makefile requires GNU Make 4.0+. Please install/use a newer version (e.g., brew install make, and run gmake instead of make))
endif

# Keep `all` as default goal despite targets defined before Makefile includes it.
.DEFAULT_GOAL := all

# Exclude betteralign and grit from the default tools
GO_TOOLS ?= $(filter-out $(GO_PKG_BETTERALIGN) $(GO_PKG_GRIT),$(GO_TOOLS_DEFAULT))

# Disable betteralign targets for all modules
GO_MODULE_SLUGS_NO_BETTERALIGN ?= $(GO_MODULE_SLUGS)

# Enable deadcode targets for all modules
GO_MODULE_SLUGS_USE_DEADCODE ?= $(GO_MODULE_SLUGS)

# Use .deadcodeignore file for deadcode false-positive filtering
DEADCODE_IGNORE_PATTERNS_FILE ?= .deadcodeignore

# Treat any unignored deadcode finding as a lint error: unreachable code is a
# defect to remove, not a note to file.
DEADCODE_ERROR_ON_UNIGNORED ?= true

# Per-test-binary timeout. Go's default is 10m, which this suite does not fit
# inside: the internal/transcode package drives maxStreamTotalEvents (1<<20)
# events through a real converter, and measured 275s-507s under -race across
# runs of identical bytes on one idle 10-core machine. The top of that range
# leaves the gate one bad machine away from a spurious "test timed out", which
# is a harness artefact reported as a product failure. The test is sound and
# its event budget is the point of it, so the fix is an honest ceiling with
# headroom rather than a weakened budget. A profiling pass confirmed the cost
# is genuine per-event JSON decode plus GC (O(1) per event), not an accident
# worth optimising away.
#
# `override` is required: CI invokes `make test GO_TEST_FLAGS=-race`, and a
# command-line variable would otherwise replace this one instead of joining it.
# With `override` the flags compose into `-race -timeout=30m`. Go's flag
# parsing is last-wins and this is appended last, so GO_TEST_TIMEOUT (not a
# -timeout written into GO_TEST_FLAGS) is the way to change the ceiling.
GO_TEST_TIMEOUT ?= 30m
override GO_TEST_FLAGS += -timeout=$(GO_TEST_TIMEOUT)

# ---
# Docker & Local Integration Tests

DOCKER_ENABLED ?= true
export DOCKER_ENABLED
DOCKER_BUILDKIT ?= 1
export DOCKER_BUILDKIT
DOCKER_CMD ?= docker
export DOCKER_CMD
DOCKER_FLAGS ?=
export DOCKER_FLAGS
DOCKER_IMAGE ?= ai-concurrency-shaper:local

INTEGRATE ?= hack/run-tests-in-docker-compose.sh
INTEGRATE_FLAGS ?=
INTEGRATE_BASE ?= $(INTEGRATE) $(INTEGRATE_FLAGS)
INTEGRATION_TESTS ?= $(sort $(wildcard integration/*.compose.yaml))
# Spelled through printf so no bare '#' appears inside $(shell): GNU Make
# 4.0-4.2 misparses it as a comment.
PROFILE_SLOW_MARKER := $(shell printf '\043test:profile:slow')
ifneq ($(IS_WINDOWS),true)
# the -l option lists _matching_ files, while -L lists _non-matching_ files
INTEGRATION_TESTS_SLOW ?= $(if $(strip $(INTEGRATION_TESTS)),$(shell grep -lxF '$(PROFILE_SLOW_MARKER)' $(INTEGRATION_TESTS)),)
INTEGRATION_TESTS_FAST ?= $(if $(strip $(INTEGRATION_TESTS)),$(shell grep -LxF '$(PROFILE_SLOW_MARKER)' $(INTEGRATION_TESTS)),)
else
INTEGRATION_TESTS_SLOW ?=
INTEGRATION_TESTS_FAST ?= $(INTEGRATION_TESTS)
endif
INTEGRATION_TEST_TARGETS := $(patsubst integration/%.compose.yaml,integration-test.%,$(INTEGRATION_TESTS))

_require_docker_enabled = $(if $(filter-out true,$(DOCKER_ENABLED)),$(error DOCKER_ENABLED=$(DOCKER_ENABLED) (must be true for Docker targets)))

##@ Docker & Local Integration

.PHONY: docker-build
docker-build: ## Build the production scratch container image from the root Dockerfile.
	$(_require_docker_enabled)
	$(DOCKER_CMD) $(DOCKER_FLAGS) build -t $(DOCKER_IMAGE) .

.PHONY: integration-tests
integration-tests: ## Run all local Docker Compose integration tests (fast then slow).
	$(_require_docker_enabled)
	@if [ -z "$(strip $(INTEGRATION_TESTS))" ]; then \
		echo "No integration tests found matching integration/*.compose.yaml" >&2; \
		exit 1; \
	fi
	@echo 'Running all integration tests'
	$(INTEGRATE_BASE) $(INTEGRATION_TESTS_FAST) $(INTEGRATION_TESTS_SLOW)

.PHONY: integration-tests-fast
integration-tests-fast: ## Run *short-running* local Docker Compose integration tests.
	$(_require_docker_enabled)
	@if [ -z "$(strip $(INTEGRATION_TESTS_FAST))" ]; then \
		echo "No fast integration tests found matching integration/*.compose.yaml" >&2; \
		exit 1; \
	fi
	@echo 'Running integration tests (fast profile)'
	$(INTEGRATE_BASE) $(INTEGRATION_TESTS_FAST)

.PHONY: integration-tests-slow
integration-tests-slow: ## Run *long-running* local Docker Compose integration tests.
	$(_require_docker_enabled)
	@if [ -z "$(strip $(INTEGRATION_TESTS_SLOW))" ]; then \
		echo 'No slow integration tests configured (#test:profile:slow)'; \
	else \
		echo 'Running integration tests (slow profile)'; \
		$(INTEGRATE_BASE) $(INTEGRATION_TESTS_SLOW); \
	fi

##+ integration-test.<name>: Run a single integration test (integration/<name>.compose.yaml).
.PHONY: $(INTEGRATION_TEST_TARGETS)
$(INTEGRATION_TEST_TARGETS): integration-test.%:
	$(_require_docker_enabled)
	$(INTEGRATE_BASE) integration/$*.compose.yaml

.PHONY: list-integration-tests
list-integration-tests: ## List all available Docker Compose integration tests.
	@echo INTEGRATION_TESTS=$(INTEGRATION_TESTS)
	@echo INTEGRATION_TESTS_FAST=$(INTEGRATION_TESTS_FAST)
	@echo INTEGRATION_TESTS_SLOW=$(INTEGRATION_TESTS_SLOW)
