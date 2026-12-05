DOCS_PORT ?= 8000

.PHONY: docs diagrams diagrams-mermaid diagrams-render

## docs: serve a live preview of docs/ at http://localhost:$(DOCS_PORT)/preview.html
docs:
	@echo "Preview: http://localhost:$(DOCS_PORT)/preview.html"
	@python3 -m http.server $(DOCS_PORT) --bind 127.0.0.1 --directory docs

## diagrams: regenerate draw.io files from Mermaid blocks, then render all .drawio to PNG
diagrams: diagrams-mermaid diagrams-render

## diagrams-mermaid: docs/*.md mermaid blocks -> docs/diagrams/<name>.drawio
diagrams-mermaid:
	@python3 scripts/mermaid2drawio.py docs/*.md

## diagrams-render: docs/**/*.drawio -> <name>.drawio.png (needs draw.io desktop; DRAWIO= to override)
diagrams-render:
	@scripts/render-diagrams.sh
