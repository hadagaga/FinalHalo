package skills

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

var bilingualSynonyms = []struct {
	keys []string
	exp  []string
}{
	{[]string{"sql注入", "盲注", "联合查询", "sqli"}, []string{"sqli", "sql", "injection"}},
	{[]string{"命令注入", "cmdi", "rce", "反弹shell", "命令执行"}, []string{"cmdi", "command", "injection", "reverse", "shell"}},
	{[]string{"模板注入", "ssti"}, []string{"ssti", "template", "injection"}},
	{[]string{"文件上传", "上传"}, []string{"upload", "file"}},
	{[]string{"文件包含", "lfi", "路径穿越", "目录穿越"}, []string{"lfi", "path", "traversal", "include", "file"}},
	{[]string{"ssrf", "内网探测", "服务端请求伪造"}, []string{"ssrf", "server", "request", "forgery", "gopher", "fastcgi"}},
	{[]string{"xxe", "实体注入"}, []string{"xxe", "xml", "entity"}},
	{[]string{"xss", "跨站脚本"}, []string{"xss", "cross", "site", "scripting"}},
	{[]string{"csrf", "跨站请求伪造"}, []string{"csrf", "request", "forgery"}},
	{[]string{"反序列化", "序列化"}, []string{"deserialization", "serialization", "unserialize", "pickle"}},
	{[]string{"越权", "水平越权", "垂直越权", "idor"}, []string{"idor", "authorization", "broken", "object"}},
	{[]string{"绕过", "免杀", "waf"}, []string{"bypass", "evasion", "waf"}},
	{[]string{"权限拒绝", "403", "401"}, []string{"401", "403", "bypass"}},
	{[]string{"登录", "认证", "鉴权", "弱口令", "验证码"}, []string{"auth", "authbypass", "authentication", "login", "bypass"}},
	{[]string{"口令", "密码", "字典", "爆破", "凭证"}, []string{"password", "passwords", "wordlist", "credential", "credentials", "brute"}},
	{[]string{"提权", "权限提升"}, []string{"privilege", "escalation", "privesc"}},
	{[]string{"横向", "横向移动", "内网移动"}, []string{"lateral", "movement", "pivot", "pivoting"}},
	{[]string{"隧道", "内网穿透", "代理转发", "跳板"}, []string{"tunnel", "tunneling", "pivot", "pivoting"}},
	{[]string{"域控", "ad域", "kerberos", "ntlm"}, []string{"active", "directory", "ad", "kerberos", "ntlm"}},
	{[]string{"证书服务", "adcs", "ad cs"}, []string{"certificate", "services", "adcs"}},
	{[]string{"请求走私", "走私"}, []string{"request", "smuggling", "desync"}},
	{[]string{"缓存投毒", "缓存欺骗", "cdn"}, []string{"cache", "poison", "deception"}},
	{[]string{"jwt", "oauth", "令牌", "伪造"}, []string{"jwt", "oauth", "token", "attack"}},
	{[]string{"堆利用", "glibc", "ptmalloc", "任意地址写"}, []string{"heap", "exploitation", "arbitrary", "write", "glibc"}},
	{[]string{"栈溢出", "rop", "格式化字符串"}, []string{"stack", "overflow", "rop", "format", "string"}},
	{[]string{"容器", "逃逸", "docker", "k8s", "kubernetes"}, []string{"container", "escape", "docker", "kubernetes", "k8s", "cdk"}},
	{[]string{"源码泄露", "git泄露", "备份文件"}, []string{"git", "githacker", "source", "leak", "backup"}},
	{[]string{"漏洞链", "利用链"}, []string{"exploit", "chain"}},
	{[]string{"杂耍", "哈希", "弱类型", "strcmp", "md5"}, []string{"type", "juggling", "magic", "hash", "strcmp", "md5"}},
	{[]string{"竞争条件", "条件竞争", "竞态"}, []string{"race", "condition", "upload"}},
	{[]string{"流量", "抓包", "pcap", "取证"}, []string{"traffic", "pcap", "forensic", "forensics"}},
	{[]string{"内存取证", "volatility"}, []string{"memory", "forensics", "volatility"}},
	{[]string{"隐写", "空白字符", "whitespace", "morse", "摩斯"}, []string{"steganography", "stego", "misc", "ctf"}},
	{[]string{"密码学", "格攻击", "rsa", "古典密码"}, []string{"crypto", "rsa", "lattice", "cipher"}},
	{[]string{"固件", "iot", "嵌入式"}, []string{"firmware", "iot", "binwalk"}},
	{[]string{"安卓", "apk", "smali", "frida"}, []string{"android", "apk", "reverse", "frida"}},
	{[]string{"小程序", "wxapkg", "微信"}, []string{"wechat", "miniprogram", "wxapkg"}},
	{[]string{"智能合约", "solidity", "web3", "defi", "重入"}, []string{"smart", "contract", "solidity", "defi", "web3"}},
	{[]string{"逆向", "反调试", "混淆", "虚拟机"}, []string{"reverse", "reversing", "anti", "debugging", "obfuscation", "vm"}},
	{[]string{"白盒", "审计", "代码审查"}, []string{"audit", "review", "whitebox"}},
	{[]string{"端口扫描", "内网扫描", "fscan"}, []string{"fscan", "scan", "port", "intranet"}},
	{[]string{"sqlite", "数据库取证", "b-tree"}, []string{"sqlite", "forensics", "database"}},
}

var bm25Stopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "when": true, "use": true,
	"this": true, "that": true, "from": true, "into": true, "are": true, "you": true,
	"your": true, "flag": true, "ctf": true, "how": true, "what": true, "can": true,
	"in": true, "on": true, "to": true, "of": true, "or": true, "a": true, "an": true, "is": true,
}

func tokenizeBM25(s string) []string {
	low := strings.ToLower(s)
	var out []string
	var ascii strings.Builder
	var cjk []rune

	flushASCII := func() {
		if ascii.Len() == 0 {
			return
		}
		tok := ascii.String()
		ascii.Reset()
		if len(tok) >= 2 && !bm25Stopwords[tok] {
			out = append(out, tok)
		}
	}
	flushCJK := func() {
		if len(cjk) == 0 {
			return
		}
		if len(cjk) == 1 {
			out = append(out, string(cjk))
		} else {
			for i := 0; i+1 < len(cjk); i++ {
				out = append(out, string(cjk[i:i+2]))
			}
		}
		cjk = cjk[:0]
	}

	for _, r := range low {
		if unicode.Is(unicode.Han, r) {
			flushASCII()
			cjk = append(cjk, r)
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			flushCJK()
			ascii.WriteRune(r)
		} else {
			flushASCII()
			flushCJK()
		}
	}
	flushASCII()
	flushCJK()
	return out
}

func expandQueryTokens(query string) []string {
	low := strings.ToLower(query)
	base := tokenizeBM25(query)
	seen := make(map[string]bool, len(base)+8)
	var out []string
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, t := range base {
		add(t)
	}
	for _, grp := range bilingualSynonyms {
		hit := false
		for _, k := range grp.keys {
			if strings.Contains(low, k) {
				hit = true
				break
			}
		}
		if hit {
			for _, e := range grp.exp {
				add(e)
			}
		}
	}
	return out
}

// SearchBM25 使用离线加权字段 BM25（CJK bigram + 双语安全同义词扩展）检索技能。
func SearchBM25(list []Skill, query string, top int) []Hit {
	n := len(list)
	if n == 0 || top <= 0 {
		return nil
	}
	qTokens := expandQueryTokens(query)
	if len(qTokens) == 0 {
		return nil
	}

	type docTF struct {
		tf  map[string]float64
		len float64
	}
	docs := make([]docTF, n)
	df := make(map[string]int)
	var sumLen float64
	for i, s := range list {
		tf := make(map[string]float64)
		addField := func(text string, w float64) {
			for _, tok := range tokenizeBM25(text) {
				tf[tok] += w
			}
		}
		addField(s.Name, 3.0)
		addField(strings.Join(s.Categories, " "), 2.0)
		addField(strings.Join(s.Headings, " "), 1.5)
		addField(s.Description, 1.0)
		var dlen float64
		for tok, c := range tf {
			df[tok]++
			dlen += c
		}
		docs[i] = docTF{tf: tf, len: dlen}
		sumLen += dlen
	}
	avgLen := sumLen / float64(n)
	if avgLen == 0 {
		avgLen = 1
	}

	const k1, b = 1.2, 0.75
	type scored struct {
		i     int
		score float64
	}
	var ranked []scored
	for i, d := range docs {
		var score float64
		for _, qt := range qTokens {
			cnt := d.tf[qt]
			if cnt == 0 {
				continue
			}
			docFreq := float64(df[qt])
			idf := math.Log((float64(n)-docFreq+0.5)/(docFreq+0.5) + 1.0)
			tfNorm := (cnt * (k1 + 1.0)) / (cnt + k1*(1.0-b+b*(d.len/avgLen)))
			score += idf * tfNorm
		}
		if score > 0 {
			ranked = append(ranked, scored{i: i, score: score})
		}
	}
	sort.Slice(ranked, func(a, b int) bool {
		if ranked[a].score != ranked[b].score {
			return ranked[a].score > ranked[b].score
		}
		return list[ranked[a].i].Name < list[ranked[b].i].Name
	})
	if len(ranked) > top {
		ranked = ranked[:top]
	}
	hits := make([]Hit, len(ranked))
	for idx, sc := range ranked {
		sk := list[sc.i]
		hits[idx] = Hit{
			Name:        sk.Name,
			Score:       math.Round(sc.score*1000) / 1000,
			Source:      "bm25",
			Categories:  sk.Categories,
			Description: sk.Description,
			Path:        sk.Path,
		}
	}
	return hits
}
