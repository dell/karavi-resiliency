# Copyright © 2025-2026 Dell Inc. or its subsidiaries. All Rights Reserved.
#
# Dell Technologies, Dell and other trademarks are trademarks of Dell Inc.
# or its subsidiaries. Other trademarks may be trademarks of their respective
# owners.

include images.mk

all: clean images

unit-test:
	@bash -c 'eval "$$(cd ../.. && tools/get-project-ci-params.sh karavi-resiliency)"; GITHUB_OUTPUT=/dev/null ../../.github/actions/go-code-tester/entrypoint.sh "$$CODE_COVERAGE_TARGET" "." "$$SKIP_LIST" "true" "$$SKIP_TEST" "$$RUN_TEST" "$$EXCLUDE_DIRECTORIES"'

clean:
	go clean ./...
	rm -f csm-common.mk
	rm -rf vendor

build: generate vendor
	GOOS=linux CGO_ENABLED=0 go build -mod=vendor -o podmon ./cmd/podmon/

build-binary:
	GOOS=linux CGO_ENABLED=0 go build -mod=vendor -o podmon ./cmd/podmon/
