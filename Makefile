.PHONY: tool check test gate check-clean tag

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

## check-clean 工作区必须完全干净（含未跟踪文件）
check-clean:
	@ status=$$(git status --porcelain); if [ -n "$$status" ]; then \
		echo "工作区不干净，禁止发版:"; echo "$$status"; exit 1; fi

## tag 自动发版：门禁 -> 按 BUMP 档位递增版本 -> 剪切 CHANGELOG -> 提交 -> 附注标签。
##   make tag              # PATCH（Bug 修复）
##   make tag BUMP=minor   # MINOR（新增向后兼容功能）
##   make tag BUMP=major   # MAJOR（破坏性变更）
## 档位核对：[Unreleased] 含 Added/Removed 条目时 PATCH 会被拒绝（SemVer 至少 MINOR）。
## 标签不自动推送，人工确认后执行: git push gtkit main <版本号>
tag: check-clean gate
	@ set -e; \
	current=$$(grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+' version.go | head -n1); \
	if [ -z "$$current" ]; then echo "version.go 中未找到版本号"; exit 1; fi; \
	maj=$$(echo $${current#v} | cut -d. -f1); \
	min=$$(echo $${current#v} | cut -d. -f2); \
	pat=$$(echo $${current#v} | cut -d. -f3); \
	case "$(BUMP)" in \
		major) new="v$$((maj+1)).0.0" ;; \
		minor) new="v$$maj.$$((min+1)).0" ;; \
		patch) new="v$$maj.$$min.$$((pat+1))" ;; \
		*) echo "BUMP 必须是 major、minor 或 patch，当前: $(BUMP)"; exit 1 ;; \
	esac; \
	if git rev-parse -q --verify "refs/tags/$$new" >/dev/null; then \
		echo "标签 $$new 已存在，请检查 version.go 与已发布标签是否脱节"; exit 1; fi; \
	entries=$$(awk '/^## \[Unreleased\]/{f=1;next} /^## \[/{f=0} f' CHANGELOG.md | grep -c '^- ' || true); \
	if [ "$$entries" -eq 0 ]; then \
		echo "CHANGELOG [Unreleased] 没有任何条目，先补全 CHANGELOG 再发版"; exit 1; fi; \
	incompatible=$$(awk '/^## \[Unreleased\]/{f=1;next} /^## \[/{f=0} f' CHANGELOG.md | \
		awk '/^### (Added|Removed)/{g=1;next} /^### /{g=0} g' | grep -c '^- ' || true); \
	if [ "$(BUMP)" = "patch" ] && [ "$$incompatible" -gt 0 ]; then \
		echo "CHANGELOG [Unreleased] 含 Added/Removed 条目，按 SemVer 不能发 PATCH；请用 make tag BUMP=minor（或 major）"; exit 1; fi; \
	today=$$(date +%Y-%m-%d); \
	printf "Bump(%s): %s -> %s\n" "$(BUMP)" "$$current" "$$new"; \
	awk -v ver="$$new" -v d="$$today" \
		'{ if ($$0 == "## [Unreleased]") { print; print ""; print "## [" ver "] - " d } else print }' \
		CHANGELOG.md > CHANGELOG.md.tmp && mv CHANGELOG.md.tmp CHANGELOG.md; \
	sed -E -i.bak 's/(const Version = ")([^"]+)(")/\1'"$$new"'\3/' version.go && rm -f version.go.bak; \
	git add version.go CHANGELOG.md; \
	git commit -m "chore(release): $$new"; \
	git tag -a "$$new" -m "版本 $$new"; \
	echo "✅ 已提交发布变更并创建附注标签 $$new（未推送，请人工执行: git push gtkit main $$new）"
