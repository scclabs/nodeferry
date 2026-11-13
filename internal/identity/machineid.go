package identity

import (
	"fmt"
	"os"
	"strings"
	"unicode"
)

// machineIDHexLen 是规范化后 machine-id 的长度：systemd 的 /etc/machine-id 与
// DMI 的 product_uuid 都是 16 字节，写成小写十六进制正好 32 个字符。
//
// 把这个长度当门禁是有来历的：读到 31 位或 36 位（带连字符没去干净）时，值本身
// "看起来像机器标识"，但它跟任何一天前签发的证书都对不上。拦在这里，错误是一句
// "长度不对"；不拦，故障表现是"证书 SAN 里的身份与本机不一致"，排查要翻到节点上去。
const machineIDHexLen = 32

// 身份文件的默认位置（契约 §2.1）。
//
// product_uuid 需要 root 且在某些容器里没有挂载——它是**回退**而不是并列来源：
// machine-id 是 systemd 的正式锚点，只有它缺失或内容非法时才轮到 DMI。
const (
	defaultMachineIDFile   = "/etc/machine-id"
	defaultProductUUIDFile = "/sys/class/dmi/id/product_uuid"
)

// CanonicalMachineID 把 machine-id / product_uuid 规范化：去掉空白与 '-'、转小写，
// 并校验结果是 32 位十六进制。
//
// 为什么要规范化而不是"原样比较"：同一个 16 字节值在两类文件里有两种长相——
// /etc/machine-id 是小写无连字符且**末尾带换行**，DMI product_uuid 常是**大写带连字符**
// 的 UUID 形态。原样比较会让同一台机器在两条读取路径下得到两个身份，于是"预登记名单
// 里明明有它"却还是被拒绝准入；统一成一种形态，身份才有唯一表示（契约 §2.1 的"唯一口径"）。
//
// 返回的是可直接写进证书 SAN 与名单的规范形态。
func CanonicalMachineID(raw string) (string, error) {
	// 先转小写再去掉分隔符：顺序不影响结果，但写成两步便于解释——
	// unicode.IsSpace 覆盖 \n \t \v 以及 DMI 文件里可能出现的其它空白。
	cleaned := strings.Map(func(r rune) rune {
		if r == '-' || unicode.IsSpace(r) {
			return -1
		}
		return r
	}, strings.ToLower(raw))

	if cleaned == "" {
		return "", fmt.Errorf("machine-id %q 去掉空白与 '-' 后为空：容器镜像里 /etc/machine-id 常是空文件，此时应由 ReadMachineID 回退 product_uuid，而不是把空串当作身份", raw)
	}
	if len(cleaned) != machineIDHexLen {
		return "", fmt.Errorf("machine-id %q 规范化后是 %d 位，应为 %d 位十六进制（16 字节，形如 0123456789abcdef0123456789abcdef）：请确认读的是 /etc/machine-id 或 /sys/class/dmi/id/product_uuid，而不是 hostname 之类的文件", raw, len(cleaned), machineIDHexLen)
	}
	for i := 0; i < len(cleaned); i++ {
		if !isHexDigit(cleaned[i]) {
			return "", fmt.Errorf("machine-id %q 规范化后在位置 %d 出现非十六进制字符 %q：16 字节的值只可能由 0-9a-f 组成，出现别的字符说明文件内容不是 machine-id", raw, i, string(cleaned[i]))
		}
	}
	return cleaned, nil
}

// isHexDigit 判断单个字节是否为十六进制数字。
//
// 自己写而不调用 strconv 的原因：这里要的是"逐字符定位到第一个坏字符"，
// 直接下标扫描比先解码再判错更能指出错在哪一位。
func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
}

// Paths 是身份读取的路径（可注入，便于单测）。
//
// 真机上 /etc/machine-id 只有一份，"文件缺失 / 内容非法 / 只读不进去"这些分支没法在
// 真机上覆盖，所以路径必须能换；本包所有文件读取都只经过它。
//
// 空字符串按"未配置"处理，**不会**回落成默认路径：默认路径是**真机**路径，测试或容器里
// 若只想验证 product_uuid 分支，静默去读 /etc/machine-id 会读到宿主机自己的身份，
// 于是测试看似通过、其实验证的是另一台机器。要默认值就显式调 DefaultPaths()。
type Paths struct {
	MachineIDFile   string // 默认 /etc/machine-id
	ProductUUIDFile string // 默认 /sys/class/dmi/id/product_uuid
}

// DefaultPaths 返回真机上的身份文件路径（契约 §2.1）。
func DefaultPaths() Paths {
	return Paths{
		MachineIDFile:   defaultMachineIDFile,
		ProductUUIDFile: defaultProductUUIDFile,
	}
}

// ReadMachineID 先读 MachineIDFile，读不到或内容非法时回退 ProductUUIDFile；
// 两者都拿不到就返回错误（契约要求：绝不生成随机值，否则一台机器两个身份）。
//
// 为什么宁可拒绝启动也不随机：随机值能让 agent"跑起来"，但 hub 侧预登记名单是按
// machine-id 索引的，随机身份等于每次都报"未登记的机器"；更糟的是同一台机器在一次
// 重装后会拿到第二个身份，把"这台机器搬过没有"的台账彻底搞乱。缺身份是环境问题，
// 该由人去补齐（systemd-machine-id-setup 或挂载 DMI），不该由程序猜。
func (p Paths) ReadMachineID() (string, error) {
	// reasons 收集每个来源失败的原因，一次性拼进错误里：节点上排障时最怕
	// "只报最后一个原因"，那样会误以为另一个来源是好的。
	var reasons []string
	sources := []struct {
		kind string
		path string
	}{
		{"machine-id", p.MachineIDFile},
		{"product_uuid", p.ProductUUIDFile},
	}

	for _, src := range sources {
		if src.path == "" {
			reasons = append(reasons, fmt.Sprintf("%s: 路径未配置（Paths 里该字段为空，未配置的路径不会被当作默认路径去读）", src.kind))
			continue
		}
		raw, err := os.ReadFile(src.path)
		if err != nil {
			reasons = append(reasons, fmt.Sprintf("%s（%s）: 读取失败: %v", src.kind, src.path, err))
			continue
		}
		id, err := CanonicalMachineID(string(raw))
		if err != nil {
			reasons = append(reasons, fmt.Sprintf("%s（%s）: 内容不可用: %v", src.kind, src.path, err))
			continue
		}
		return id, nil
	}

	return "", fmt.Errorf("拿不到本机 machine-id，agent 应拒绝启动（契约 §2.1：绝不生成随机值）。逐个来源的结果：%s。下一步：在节点上确认 `cat %s` 有 32 位十六进制内容（空的就执行 systemd-machine-id-setup），或确认 `cat %s` 可读（DMI 通常需要 root，容器里可能没挂载 /sys/class/dmi/id）；补齐后重启 agent，若该机器是预先登记过的，还要保证 hub 侧预登记名单里的值与这里读出来的一致",
		strings.Join(reasons, "；"), defaultMachineIDFile, defaultProductUUIDFile)
}
