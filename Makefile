.PHONY: tool check test gate check-clean changelog-draft tag

LINT_TARGETS ?= ./...

# tag 的版本递增档位：patch | minor | major
BUMP ?= patch

tool: ## Lint Go code with the installed golangci-lint
	@ echo "▶️ golangci-lint run"
	golangci-lint run $(LINT_TARGETS)
	gofumpt -l -w .
	@ echo "✅ golangci-lint run"

## govulncheck 检查漏洞 go install golang.org/x/vuln/cmd/govulncheck@latest
check:
	govulncheck $(LINT_TARGETS)

test:
	go test -race -count=1 -timeout=5m ./...

## gate 发布门禁：格式、静态检查、依赖一致性、漏洞扫描、竞态测试
gate:
	@ echo "▶️ gofmt"
	@ fmtout=$$(gofmt -l .); if [ -n "$$fmtout" ]; then echo "gofmt 未通过:"; echo "$$fmtout"; exit 1; fi
	go vet ./...
	golangci-lint run $(LINT_TARGETS)
	go mod tidy -diff
	go mod verify
	govulncheck ./...
	go test -race -count=1 -timeout=5m ./...
	@ echo "✅ gate 全部通过"

## changelog-draft 预览将自动生成的 CHANGELOG 草稿（基于上个版本以来的 conventional commits）
changelog-draft:
	@ bash scripts/release.sh --draft

## check-clean 工作区必须完全干净（含未跟踪文件）
check-clean:
	@ status=$$(git status --porcelain); if [ -n "$$status" ]; then \
		echo "工作区不干净，禁止发版:"; echo "$$status"; exit 1; fi

## tag 自动发版：门禁 -> 按 BUMP 档位递增版本 -> CHANGELOG 自动生成 -> 提交 -> 附注标签。
##   make tag              # PATCH（Bug 修复）
##   make tag BUMP=minor   # MINOR（新增向后兼容功能）
##   make tag BUMP=major   # MAJOR（破坏性变更）
## 档位核对基于提交类型：范围内有 feat 提交拒绝 PATCH，有破坏性变更提交要求 MAJOR。
## CHANGELOG 区段从 conventional commits 自动生成（已人工写好对应版本区段时跳过）。
## 标签不自动推送，人工确认后执行: git push gtkit main <版本号>
tag: check-clean gate
	@ bash scripts/release.sh $(BUMP)
