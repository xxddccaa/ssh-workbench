FULL_TEST: PASS

已完成全量验收命令 `make test && make build` 前台同步执行并全部通过。

### 全量验证结果

- **分支与提交**：`relay/agen-175` @ `241aac8c0c75fe7b67c266f658be5bd9f8cd94ed`（共 24 files changed, 2200 insertions(+), 30 deletions(-)，无未提交项目改动）
- **`make check-contracts`**：PASS（`check:api` 与 `check-go-contract.sh` 零漂移）
- **`go test -race ./...`**：PASS（全部 Go 包竞态测试通过）
- **`go vet ./...`**：PASS
- **`env -u NODE_OPTIONS npm --prefix web run typecheck`**：PASS（`tsc --noEmit`）
- **`env -u NODE_OPTIONS npm --prefix web test`**：PASS（17 test files, 96 tests passed）
- **`make build`**：PASS（`vite build` + `go build -trimpath -ldflags="-s -w" -o bin/sshw ./cmd/sshw`）
