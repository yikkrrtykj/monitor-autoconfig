# B0-3 Stack 与模块身份夹具

分类：**合成（synthetic）**。仓库没有 Cisco ENTITY-MIB 的 V1 或现场样本，这些文件按 ENTITY-MIB 的形状编写：保留地址段（192.0.2.0/24）、虚构序列号（`FXS…`）、虚构 sysObjectID 与相对时间。

每个文件是一组按顺序回放的观测及其预期结果，预期由规则推导手写，独立于实现。回放入口：`go test ./internal/inventory -run TestStackAndModuleFixtures`。

`capabilities` 表示真实设备与固件是否提供该类证据：全部为 `Unknown`，因为没有可核查的设备证据。夹具只证明 B0 对“证据存在、缺失、矛盾、迟到”各情形的处理规则，不证明任何型号实际上报这些证据。获得真实样本后，按 [夹具合同](../../../docs/v2/FIXTURE-CONTRACT.md) 先脱敏、再以新文件加入，并据证据更新能力矩阵。
