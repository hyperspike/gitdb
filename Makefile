DOCS_PORT ?= 8000

.PHONY: docs docs-build diagrams diagrams-mermaid diagrams-render

## docs: live-reloading preview of the docs site at http://localhost:$(DOCS_PORT) (needs mdbook)
docs:
	@mdbook serve --hostname 127.0.0.1 --port $(DOCS_PORT)

## docs-build: build the docs site into book/
docs-build:
	@mdbook build

## diagrams: regenerate draw.io files from Mermaid blocks, then render all .drawio to PNG
diagrams: diagrams-mermaid diagrams-render

## diagrams-mermaid: docs/*.md mermaid blocks -> docs/diagrams/<name>.drawio
diagrams-mermaid:
	@python3 scripts/mermaid2drawio.py docs/*.md

## diagrams-render: docs/**/*.drawio -> <name>.drawio.png (needs draw.io desktop; DRAWIO= to override)
diagrams-render:
	@scripts/render-diagrams.sh
