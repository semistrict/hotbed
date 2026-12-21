# The hotbed binary does not embed the UI: the cf-controller Worker serves ui/dist.
.PHONY: build ui sqlc proto skills test dev-cockpit release-local

release-local:
	./scripts/release-local.sh

build:
	go build -o bin/hotbed ./cmd/hotbed

dev-cockpit:
	go run ./cmd/dev-cockpit

ui:
	pnpm install --frozen-lockfile --filter @hotbed/ui... --filter @hotbed/mobile...
	node scripts/bundle-web-assets.mjs

sqlc:
	sqlc generate

proto:
	go tool buf generate
	# buf.gen.yaml has clean: true on cf-controller/src/gen, which removes
	# mcp-tools.json; regenerate it alongside the proto bindings.
	go generate ./skills
	# vp check refuses the controller's generated code unformatted.
	pnpm -C cf-controller exec vp fmt src/gen

skills:
	go generate ./skills

test:
	pnpm -C cf-controller run build
	go test -race ./...
	pnpm -C cf-controller run check
	pnpm -C cf-controller test
	pnpm --filter @hotbed/core test
	pnpm --filter @hotbed/core typecheck
	pnpm --filter @hotbed/ui test
	pnpm --filter @hotbed/ui typecheck
	pnpm --filter @hotbed/mobile test
	pnpm --filter @hotbed/mobile typecheck
