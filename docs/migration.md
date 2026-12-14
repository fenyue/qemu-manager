# 迁移记录：0-def/qemu-manager → ai/qemumanager

- 日期：2026-12-11
- 源：`/Volumes/data/code/0-def/qemu-manager/`（0-def 父仓库的子目录）
- 目标：`/Volumes/data/code/ai/qemumanager/`（独立 git 仓库，主分支 `main`）

## 做了什么

1. **保留历史**：在 0-def 里用 `git subtree split --prefix=qemu-manager` 导出 5 条提交，新仓库以其为起点，提交哈希内容与原来逐条对应（哈希值因路径前缀变化而不同）。
2. **目录整理**：`design.md`、`plan.md`、`acceptance.md` 从根目录移到 `docs/`；新增本文件。
3. **路径更新**：README、三份文档、`internal/launchd/launchd_test.go` 中的源码路径改为新位置；`task/2026-12-10-立项.md` 加迁出说明。
4. **生成产物**（不入 git，只落盘）：`bin/`、`dist/`、`drivers/` 原样复制；根目录那个 12-10 的旧二进制改放 `dist/archive/qemu-manager-20261210-stale`。

## 没搬的东西

`tmp/` 里约 3.3 GB 的测试临时数据没有搬：四套 Edge 浏览器配置目录（约 1.9 GB）、便携 QEMU 包（713 MB）、便携包解压目录（725 MB）、E2E 虚拟机盘（约 80 MB）。这些都是可重新生成的测试数据。`tmp/` 里的小文件（日志、截图、探针脚本、测试 JSON）已保留。

## 没动的东西

- 生产服务：二进制仍是 `/Users/example/apps/tools/qemu-manager/bin/qemu-manager`，8787 未重启，运行中的虚拟机未受影响。
- 源目录 `0-def/qemu-manager/` 原样保留，确认新位置可用后可自行删除。
