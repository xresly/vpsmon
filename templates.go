package main

import (
	"fmt"
	"html/template"
	"net/http"
	"time"
)

var funcMap = template.FuncMap{
	// dtLocal converts a stored datetime ("2006-01-02 15:04", or a
	// legacy date-only value) into the "2006-01-02T15:04" shape a
	// datetime-local input expects.
	"dtLocal": func(s string) string {
		if t, ok := parseDateTime(s); ok {
			return t.Format("2006-01-02T15:04")
		}
		return ""
	},
	"f1": func(v float64) string { return fmt.Sprintf("%.1f", v) },
	"f2": func(v float64) string { return fmt.Sprintf("%.2f", v) },
	// gu formats a value given in G with an adaptive unit: below 1 G it
	// is shown in M (1 G = 1024 M), otherwise in G.
	"gu": func(v float64) string {
		if v < 1 {
			m := v * 1024
			if m <= 0 {
				return "0 M"
			}
			if m < 10 {
				return fmt.Sprintf("%.1f M", m)
			}
			return fmt.Sprintf("%.0f M", m)
		}
		if v < 10 {
			return fmt.Sprintf("%.2f G", v)
		}
		return fmt.Sprintf("%.1f G", v)
	},
	"pct": func(v float64) string { return fmt.Sprintf("%.0f%%", v) },
	"barpct": func(used, quota float64) float64 {
		if quota <= 0 {
			return 0
		}
		p := used / quota * 100
		if p > 100 {
			return 100
		}
		return p
	},
	// dle dereferences a *int days-left value; nil becomes a huge
	// number so template comparisons simply never trigger.
	"dle": func(p *int) int {
		if p == nil {
			return 1 << 30
		}
		return *p
	},
	// daysUntil returns whole calendar days from today to a stored
	// datetime ("2006-01-02 15:04"), or nil when unset/unparseable.
	// Same calendar-day convention as the expiry DaysLeft.
	"daysUntil": func(s string) *int {
		t, ok := parseDateTime(s)
		if !ok {
			return nil
		}
		now := time.Now()
		day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, now.Location())
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		d := int(day.Sub(today).Hours() / 24)
		return &d
	},
	"ago": func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		d := time.Since(t)
		if d < time.Minute {
			return "刚刚"
		}
		if d < time.Hour {
			return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
		}
		return fmt.Sprintf("%.1f 小时前", d.Hours())
	},
	"timef": func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.Format("01-02 15:04:05")
	},
}

const css = `
body{font-family:system-ui,sans-serif;background:#0f1419;color:#e6e6e6;margin:0;padding:20px}
h1{font-size:20px;margin:0 0 4px}h2{font-size:16px;margin:22px 0 8px}
.sub{color:#9aa4b2;font-size:13px;margin-bottom:16px}
nav{display:flex;gap:14px;align-items:center;margin-bottom:18px;flex-wrap:wrap}
nav a{color:#9aa4b2;text-decoration:none;font-size:15px;padding:6px 10px;border-radius:6px}
nav a.act{color:#fff;background:#2563eb}
nav form{margin-left:auto}
nav button{background:none;border:0;color:#9aa4b2;cursor:pointer;font-size:14px}
.dot{display:inline-block;width:9px;height:9px;border-radius:50%;margin-right:6px}
.on{background:#22c55e}.off{background:#ef4444}
.bar{height:8px;background:#26303c;border-radius:4px;display:block;overflow:hidden}
.bar>i{display:block;height:100%;border-radius:4px;background:#2563eb}
.bar>i.warn{background:#f59e0b}.bar>i.bad{background:#ef4444}
.grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(min(350px,100%),1fr));gap:16px}
.node{background:linear-gradient(180deg,#1d2836,#1a222c);border:1px solid #2a3646;border-radius:14px;padding:18px;box-shadow:0 4px 16px rgba(0,0,0,.28)}
.node.off{opacity:.72}
.nhead{display:flex;align-items:flex-start;gap:8px}
.nname{font-size:17px;font-weight:700}
.nmeta{color:#9aa4b2;font-size:12px;margin-top:3px;word-break:break-all}
.nhead form{margin-left:auto}
.nhead .delbtn{margin-top:0}
.big{font-size:31px;font-weight:700;margin:16px 0 0;line-height:1.15}
.big small{font-size:13px;color:#9aa4b2;font-weight:400;margin-left:4px}
.pbar{height:10px;background:#26303c;border-radius:5px;overflow:hidden;margin:12px 0 7px}
.pbar>i{display:block;height:100%;border-radius:5px;background:linear-gradient(90deg,#2563eb,#38bdf8)}
.pbar>i.warn{background:linear-gradient(90deg,#d97706,#f59e0b)}
.pbar>i.bad{background:linear-gradient(90deg,#dc2626,#f87171)}
.prow{display:flex;justify-content:space-between;gap:10px;font-size:13px;color:#9aa4b2}
.prow b{color:#e6e6e6;font-weight:600}
.stats{display:grid;grid-template-columns:1fr 1fr 1fr;gap:10px;margin-top:15px}
.stat{background:#131b24;border:1px solid #232d38;border-radius:10px;padding:9px 11px;min-width:0}
.stat .k{font-size:11px;color:#9aa4b2;margin-bottom:3px;white-space:nowrap}
.stat .v{font-size:16px;font-weight:700;white-space:nowrap}
.stat .s{font-size:11px;color:#9aa4b2;margin-top:2px;white-space:nowrap}
.meters{margin-top:15px;display:grid;gap:9px}
.meter{display:grid;grid-template-columns:32px 1fr 46px;align-items:center;gap:9px;font-size:12px;color:#9aa4b2}
.meter .mv{color:#e6e6e6;text-align:right;font-size:12px}
.nfoot{display:flex;flex-wrap:wrap;gap:5px 16px;margin-top:15px;padding-top:12px;border-top:1px solid #232d38;font-size:12px;color:#9aa4b2}
.nfoot b{color:#cbd5e1;font-weight:600}
.badge{display:inline-block;padding:0 8px;border-radius:99px;font-size:11px;line-height:19px;background:#14532d;color:#bbf7d0;margin-left:5px;vertical-align:1px}
.badge.warnb{background:#713f12;color:#fde68a}
.badge.badb{background:#7f1d1d;color:#fecaca}
small{color:#9aa4b2}
.card{background:#1a222c;border-radius:10px;padding:18px;max-width:640px}
label{display:block;font-size:13px;color:#9aa4b2;margin:12px 0 4px}
input[type=text],input[type=password],input[type=number],select,textarea{width:100%;box-sizing:border-box;padding:10px;border-radius:6px;border:1px solid #374151;background:#0f1419;color:#e6e6e6;font-size:16px}
textarea{font-family:inherit;line-height:1.5}
table.ct{border-collapse:collapse;width:100%;font-size:13px}
table.ct th,table.ct td{border-bottom:1px solid #232d38;padding:7px 8px;text-align:left;white-space:nowrap}
table.ct th{color:#9aa4b2;font-weight:600}
input[type=checkbox]{transform:scale(1.2);margin-right:8px}
button.btn{margin-top:16px;padding:9px 18px;min-height:44px;border:0;border-radius:6px;background:#2563eb;color:#fff;cursor:pointer;font-size:15px}
button.alt{background:#374151}
.ok{background:#14532d;color:#bbf7d0;padding:10px 14px;border-radius:8px;margin-bottom:14px;max-width:640px}
.err{background:#7f1d1d;color:#fecaca;padding:10px 14px;border-radius:8px;margin-bottom:14px;max-width:640px}
.hint{color:#9aa4b2;font-size:13px;line-height:1.6}
code{background:#26303c;padding:1px 5px;border-radius:4px;word-break:break-all}
.delbtn{background:none;border:1px solid #374151;color:#9aa4b2;border-radius:6px;padding:3px 12px;font-size:12px;cursor:pointer;margin-top:5px;min-height:28px}
.delbtn:hover{color:#f87171;border-color:#f87171}
@media (max-width:860px){
body{padding:12px}
h1{font-size:18px}h2{font-size:15px;margin:18px 0 6px}
.sub{font-size:12px}
nav{gap:4px;margin-bottom:14px}
nav a{font-size:14px;padding:9px 10px}
nav button{font-size:14px;padding:9px 6px}
.card{padding:14px}
.node{padding:15px}
.big{font-size:27px}
.stats{gap:8px}
.stat .v{font-size:14px}
}
`

func navHTML(active, csrf string) string {
	items := []struct{ href, name string }{
		{"/", "看板"}, {"/client", "客户端"}, {"/server", "服务端"}, {"/chain", "流量链"}, {"/settings", "设置"},
	}
	s := "<nav>"
	for _, it := range items {
		cls := ""
		if it.href == active {
			cls = ` class="act"`
		}
		s += `<a href="` + it.href + `"` + cls + `>` + it.name + `</a>`
	}
	s += `<form method="post" action="/logout"><input type="hidden" name="csrf" value="` + csrf + `"><button type="submit">退出登录</button></form></nav>`
	return s
}

func page(active, csrf, body string) string {
	return `<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width, initial-scale=1">` +
		`<title>VPS 监控</title><style>` + css + `</style></head><body>` +
		navHTML(active, csrf) + body + `</body></html>`
}

// ---------- login ----------

func renderLogin(w http.ResponseWriter, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	err := ""
	if errMsg != "" {
		err = `<div class="err">` + errMsg + `</div>`
	}
	fmt.Fprint(w, `<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">`+
		`<meta name="viewport" content="width=device-width, initial-scale=1">`+
		`<title>VPS 监控 - 登录</title><style>`+css+`</style></head>`+
		`<body><div style="display:flex;justify-content:center;padding-top:12vh"><div>`+
		`<h1>VPS 监控</h1><div class="sub">vpsmon `+version+`</div>`+err+
		`<form method="post" action="/login" class="card" style="width:min(300px,84vw)">`+
		`<label>用户名</label><input type="text" name="username" autocomplete="username">`+
		`<label>密码</label><input type="password" name="password" autocomplete="current-password">`+
		`<button class="btn" type="submit" style="width:100%">登录</button></form>`+
		`</div></div></body></html>`)
}

// ---------- dashboard ----------

type dashboardData struct {
	Nodes         []*nodeEntry
	ServerEnabled bool
	ClientEnabled bool
	CSRF          string
}

var dashTmpl = template.Must(template.New("dash").Funcs(funcMap).Parse(`
<h1>VPS 监控</h1>
<div class="sub">页面每 30 秒自动刷新 · 单位 G（小于 1 G 显示为 M）{{if not .ServerEnabled}} · 服务端未启用{{end}}{{if not .ClientEnabled}} · 本机客户端未启用{{end}}</div>
{{if and (not .ServerEnabled) (not .ClientEnabled)}}<div class="card hint">服务端与客户端都未启用。去 <a href="/server" style="color:#93c5fd">服务端</a> 打开汇总，或去 <a href="/client" style="color:#93c5fd">客户端</a> 把本机接入一台服务端。</div>{{end}}
<div class="grid">
{{range .Nodes}}
<div class="node{{if not .Online}} off{{end}}">
<div class="nhead">
<div>
<div class="nname"><span class="dot {{if .Online}}on{{else}}off{{end}}"></span>{{.Report.Node}}{{if .Self}} <small style="color:#9aa4b2;font-size:12px">(本机)</small>{{end}}</div>
<div class="nmeta">{{.Report.Hostname}} · {{.Report.OS}}</div>
</div>
<form method="post" action="/nodes/delete" onsubmit="return confirm('从看板删除节点 {{.Report.Node}}？客户端不受影响，下次上报后会重新出现。')"><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="node" value="{{.Report.Node}}"><button type="submit" class="delbtn">删除</button></form>
</div>
<div class="big">{{gu .Report.Traffic.RemainingG}}<small>剩余流量</small></div>
<div class="pbar"><i style="width:{{barpct .Report.Traffic.CycleUsedG .Report.Traffic.QuotaG}}%" class="{{if gt (barpct .Report.Traffic.CycleUsedG .Report.Traffic.QuotaG) 95.0}}bad{{else if gt (barpct .Report.Traffic.CycleUsedG .Report.Traffic.QuotaG) 80.0}}warn{{end}}"></i></div>
<div class="prow"><span>本周期已用 <b>{{gu .Report.Traffic.CycleUsedG}}</b> / {{gu .Report.Traffic.QuotaG}}</span><span>已用 <b>{{pct (barpct .Report.Traffic.CycleUsedG .Report.Traffic.QuotaG)}}</b></span></div>
<div class="stats">
<div class="stat"><div class="k">今日流量</div><div class="v">{{gu .Report.Traffic.TodayG}}</div><div class="s">↓ {{gu .Report.Traffic.TodayRXG}} · ↑ {{gu .Report.Traffic.TodayTXG}}</div></div>
<div class="stat"><div class="k">过去 5 分钟</div><div class="v">{{gu .Report.Traffic.Last5mG}}</div><div class="s">↓ {{gu .Report.Traffic.Last5mRXG}} · ↑ {{gu .Report.Traffic.Last5mTXG}}</div></div>
<div class="stat"><div class="k">累计流量</div><div class="v">{{gu .Report.Traffic.TotalG}}</div><div class="s">本机累计计数</div></div>
</div>
<div class="meters">
<div class="meter"><span>CPU</span><span class="bar"><i style="width:{{printf "%.0f" .Report.CPUPct}}%" class="{{if gt .Report.CPUPct 95.0}}bad{{else if gt .Report.CPUPct 80.0}}warn{{end}}"></i></span><span class="mv">{{pct .Report.CPUPct}}</span></div>
<div class="meter"><span>内存</span><span class="bar"><i style="width:{{printf "%.0f" .Report.MemPct}}%" class="{{if gt .Report.MemPct 95.0}}bad{{else if gt .Report.MemPct 80.0}}warn{{end}}"></i></span><span class="mv">{{pct .Report.MemPct}}</span></div>
<div class="meter"><span>磁盘</span><span class="bar"><i style="width:{{printf "%.0f" .Report.DiskPct}}%" class="{{if gt .Report.DiskPct 95.0}}bad{{else if gt .Report.DiskPct 80.0}}warn{{end}}"></i></span><span class="mv">{{pct .Report.DiskPct}}</span></div>
</div>
<div class="nfoot">
<span>下次重置 <b>{{if .Report.Traffic.NextReset}}{{.Report.Traffic.NextReset}}{{else}}-{{end}}</b>{{with daysUntil .Report.Traffic.NextReset}}<span class="badge">剩 {{.}} 天</span>{{end}}</span>
<span>到期 <b>{{if .Report.Traffic.Expiry}}{{.Report.Traffic.Expiry}}{{else}}-{{end}}</b>{{if .Report.Traffic.DaysLeft}}<span class="badge {{if le (dle .Report.Traffic.DaysLeft) 7}}badb{{else if le (dle .Report.Traffic.DaysLeft) 30}}warnb{{end}}">剩 {{dle .Report.Traffic.DaysLeft}} 天</span>{{end}}</span>
<span>汇报 <b>{{ago .ReceivedAt}}</b></span>
<span>内存 <b>{{gu .Report.MemUsedG}} / {{gu .Report.MemTotalG}}</b></span>
<span>磁盘 <b>{{gu .Report.DiskUsedG}} / {{gu .Report.DiskTotalG}}</b></span>
</div>
</div>
{{else}}
<div class="card hint">暂无节点汇报</div>
{{end}}
</div>
<script>setTimeout(function(){location.reload()}, 30000)</script>`))

func renderDashboard(w http.ResponseWriter, s *session, d dashboardData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	body := &strBuf{}
	if err := dashTmpl.Execute(body, d); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	fmt.Fprint(w, page("/", s.CSRF, body.s))
}

// ---------- client page ----------

type clientPageData struct {
	Cfg          ClientConfig
	Saved        bool
	Running      bool
	LastAt       time.Time
	LastError    string
	Last         *Report
	Ifaces       []ifaceInfo
	DefaultIface string
}

var clientTmpl = template.Must(template.New("client").Funcs(funcMap).Parse(`
<h1>客户端设置</h1>
<div class="sub">本机作为客户端，每 {{.Cfg.ReportIntervalSec}} 秒向服务端汇报一次</div>
{{if .Saved}}<div class="ok">已保存并生效</div>{{end}}
<div class="card" style="margin-bottom:18px">
<div>状态：{{if .Running}}<span class="dot on"></span>运行中{{else}}<span class="dot off"></span>未运行{{end}}
{{if .Last}} · 最近汇报 {{timef .LastAt}}{{if .LastError}} · <span style="color:#fca5a5">失败：{{.LastError}}</span>{{end}}<br>
本周期已用 {{gu .Last.Traffic.CycleUsedG}} / {{gu .Last.Traffic.QuotaG}} · 剩余 {{gu .Last.Traffic.RemainingG}} · 今日 {{gu .Last.Traffic.TodayG}} · 累计 {{gu .Last.Traffic.TotalG}}{{end}}</div>
</div>
<form method="post" action="/client" class="card">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label><input type="checkbox" name="enabled" {{if .Cfg.Enabled}}checked{{end}}>启用客户端</label>
<label>服务端地址（不带路径，如 https://data.121436.xyz:18080）</label>
<input type="text" name="server_url" value="{{.Cfg.ServerURL}}">
<label>上报 token（与服务端的 ingest token 一致；留空 = 不修改）</label>
<input type="text" name="token" value="" placeholder="{{if .Cfg.Token}}已设置{{else}}未设置{{end}}">
<label>节点名</label>
<input type="text" name="node_name" value="{{.Cfg.NodeName}}">
<label>流量配额（G）</label>
<input type="number" step="0.1" name="quota_g" value="{{.Cfg.QuotaG}}">
<label>下次重置日期（精确到分，可空）</label>
<input type="datetime-local" name="next_reset" value="{{dtLocal .Cfg.NextReset}}">
<div class="hint">流量按 30 天一个周期：到达这个时刻自动重置已用流量，并把下次重置顺延 30 天（本机时区）。留空 = 不自动重置。</div>
<label>到期时间（精确到分，可空）</label>
<input type="datetime-local" name="expiry" value="{{dtLocal .Cfg.Expiry}}">
<label>初始已用流量（G）— 仅在首次运行或重新播种时生效</label>
<input type="number" step="0.1" name="initial_used_g" value="{{.Cfg.InitialUsedG}}">
<label>计费口径</label>
<select name="traffic_mode">
<option value="both" {{if eq .Cfg.TrafficMode "both"}}selected{{end}}>both — 上下行相加</option>
<option value="out" {{if eq .Cfg.TrafficMode "out"}}selected{{end}}>out — 只算出站</option>
<option value="in" {{if eq .Cfg.TrafficMode "in"}}selected{{end}}>in — 只算入站</option>
<option value="max" {{if eq .Cfg.TrafficMode "max"}}selected{{end}}>max — 取上下行较大值</option>
</select>
<label>统计网卡</label>
<input type="text" name="interface" value="{{.Cfg.Interface}}" list="iface-list" placeholder="auto 或 eth0,eth1">
<datalist id="iface-list">
<option value="auto">auto — 自动选择（默认路由网卡{{if .DefaultIface}}：{{.DefaultIface}}{{end}}）</option>
{{range .Ifaces}}<option value="{{.Name}}">{{.Label}}</option>{{end}}
</datalist>
<div class="hint">一般保持 auto 即可（只统计默认路由网卡）。IPv4 与 IPv6 分别走不同网卡时，填逗号分隔的多块网卡（如 eth0,eth1），统计会把它们相加。不要同时填隧道网卡和它底层的物理网卡（如 wg 与 eth0），同一份流量会被重复计算。{{range .Ifaces}}<br>· {{.Label}}{{end}}</div>
<label>采样间隔（秒）</label>
<input type="number" name="sample_interval_sec" value="{{.Cfg.SampleIntervalSec}}">
<label>汇报间隔（秒）</label>
<input type="number" name="report_interval_sec" value="{{.Cfg.ReportIntervalSec}}">
<h2>流量链</h2>
<div class="hint">流量链把几台机器串成一个环，轮流传递一段生成的数据流，让环上每台同时消耗上行和下行流量。在服务端的「流量链」页统一设置速率与时长、确认总流量后启动，本机只需在这里启用并填好公开地址。</div>
<label><input type="checkbox" name="chain_enabled" {{if .Cfg.ChainEnabled}}checked{{end}}>启用流量链</label>
<label>监听端口（上一跳连进来的端口，留空保存后自动填 48097）</label>
<input type="number" name="chain_listen_port" value="{{.Cfg.ChainListenPort}}">
<div class="hint">这个端口必须能被环上的上一台机器访问到（防火墙要放行）。</div>
<label>公开地址（上一跳拨入用的地址：域名或 IP，可带端口）</label>
<input type="text" name="chain_public_addr" value="{{.Cfg.ChainPublicAddr}}" placeholder="如 node.example.com 或 1.2.3.4:48097">
<div class="hint">只填主机名/IP 时，汇报时会自动补上监听端口。IPv6 地址请写成 [addr]:port 或裸地址（会自动加括号）。留空 = 不对外公布地址，环上的上一台将无法连入。</div>
{{if and .Cfg.ChainEnabled .Last .Last.Chain}}<div class="hint">本机参与的链会话：{{range .Last.Chain}}<br>· <code>{{.SessionID}}</code> — {{.State}} · ↓ {{gu .RXG}} · ↑ {{gu .TXG}}{{if .Error}} · 错误：{{.Error}}{{end}}{{end}}</div>{{end}}
<button class="btn" type="submit">保存并生效</button>
</form>
<h2>重新播种</h2>
<form method="post" action="/client/reseed" class="card" onsubmit="return confirm('将清空本机流量账本并按下面的已用量重新开始，确定？')">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<div class="hint">清空本机累计计数，把"本周期已用"设为下面这个数（G，通常填面板上当前的已用量），然后重新开始记账。换套餐、改重置日期、或账对不上时用。</div>
<label>本周期已用（G）</label>
<input type="number" step="0.1" name="seed_g" value="0">
<button class="btn alt" type="submit">重新播种</button>
</form>`))

type clientView struct {
	clientPageData
	CSRF string
}

func renderClient(w http.ResponseWriter, s *session, d clientPageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	body := &strBuf{}
	if err := clientTmpl.Execute(body, clientView{d, s.CSRF}); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	fmt.Fprint(w, page("/client", s.CSRF, body.s))
}

// ---------- server page ----------

type serverPageData struct {
	Cfg       ServerConfig
	Saved     bool
	NodeNum   int
	PanelPort int
	TLS       bool
}

var serverTmpl = template.Must(template.New("server").Funcs(funcMap).Parse(`
<h1>服务端设置</h1>
<div class="sub">本机作为服务端，接收其它机器的汇报并在看板展示（只展示，不汇总）</div>
{{if .Saved}}<div class="ok">已保存并生效</div>{{end}}
<div class="card" style="margin-bottom:18px">当前已收到 {{.NodeNum}} 个节点的汇报。客户端上报地址就是本面板地址加 <code>/api/report</code>，例如 <code>{{if .TLS}}https{{else}}http{{end}}://&lt;本机地址&gt;:{{.PanelPort}}/api/report</code>，客户端的服务端地址填到端口为止。</div>
<form method="post" action="/server" class="card">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label><input type="checkbox" name="enabled" {{if .Cfg.Enabled}}checked{{end}}>启用服务端</label>
<label>上报 token（ingest token，客户端填这个）</label>
<input type="text" name="ingest_token" value="{{.Cfg.IngestToken}}">
<button class="btn" type="submit">保存</button>
</form>
<form method="post" action="/server/gentoken" style="max-width:640px">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<button class="btn alt" type="submit">随机生成新 token</button>
<span class="hint">生成后所有客户端都要改成新 token 才能继续汇报。</span>
</form>`))

type serverView struct {
	serverPageData
	CSRF string
}

func renderServer(w http.ResponseWriter, s *session, d serverPageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	body := &strBuf{}
	if err := serverTmpl.Execute(body, serverView{d, s.CSRF}); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	fmt.Fprint(w, page("/server", s.CSRF, body.s))
}

// ---------- settings page ----------

type settingsData struct {
	Cfg   WebConfig
	Saved bool
	Error string
}

var settingsTmpl = template.Must(template.New("settings").Funcs(funcMap).Parse(`
<h1>设置</h1>
<div class="sub">面板账户与监听设置</div>
{{if .Saved}}<div class="ok">已保存</div>{{end}}
{{if .Error}}<div class="err">{{.Error}}</div>{{end}}
<form method="post" action="/settings" class="card">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label>用户名</label>
<input type="text" name="username" value="{{.Cfg.Username}}">
<label>新密码（留空 = 不修改）</label>
<input type="password" name="new_password" autocomplete="new-password">
<label>确认新密码</label>
<input type="password" name="new_password2" autocomplete="new-password">
<label>API token（只读，供程序读取 /api/nodes；留空 = 不修改）</label>
<input type="text" name="api_token" value="" placeholder="{{if .Cfg.APIToken}}已设置{{else}}未设置{{end}}">
<label>WebUI 端口（改后立即在新端口监听，本页会给出新地址）</label>
<input type="number" name="port" value="{{.Cfg.Port}}">
<label>HTTPS 证书路径（fullchain，可空）</label>
<input type="text" name="tls_cert" value="{{.Cfg.TLSCert}}">
<label>HTTPS 私钥路径（可空）</label>
<input type="text" name="tls_key" value="{{.Cfg.TLSKey}}">
<button class="btn" type="submit">保存</button>
</form>
<form method="post" action="/settings/genapi" style="max-width:640px;margin-top:14px">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<button class="btn alt" type="submit">随机生成 API token</button>
</form>`))

type settingsView struct {
	settingsData
	CSRF string
}

func renderSettings(w http.ResponseWriter, s *session, d settingsData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	body := &strBuf{}
	if err := settingsTmpl.Execute(body, settingsView{d, s.CSRF}); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	fmt.Fprint(w, page("/settings", s.CSRF, body.s))
}

// ---------- chain page ----------

var chainTmpl = template.Must(template.New("chain").Funcs(funcMap).Parse(`
<h1>流量链</h1>
<div class="sub">把几台机器按名单顺序串起来，传递一段生成的数据流。名单决定拓扑：最后一个成员与第一个相同 = 环形传输（每台收发双向）；不同 = 单向传输（发起方只发、末端只收、中继收发转发）。每条链是一个按周重复的定时任务：在设定的时间窗口内、勾选的星期里自动运行，直到停止并删除。可以同时运行多条链；暂停是窗口之外的手动覆盖（暂停后窗口内也不跑，继续后恢复按表运行），停止后即删除、不再显示。时间按面板服务器的本地时间（JST）计算。</div>
{{range .Sessions}}
<div class="card" style="margin-bottom:18px;max-width:760px">
<div>会话 <code>{{.Sess.ID}}</code> · 状态 <b>{{.PhaseLabel}}</b> · 速率 {{printf "%g" .Sess.RateMbps}} Mbps · 窗口 {{.WindowText}} · 重复 {{.WeekdayText}}</div>
<div style="margin-top:4px">路径 {{.PathText}}</div>
{{if eq .Mode "line"}}<div style="margin-top:6px">每个窗口：发起方发送 <b>{{gu .EndWinG}}</b> · 末端接收 <b>{{gu .EndWinG}}</b> · 中继每台（上下行合计）<b>{{gu .PerWindowG}}</b> · 全程合计 <b>{{gu .TotalWinG}}</b> · 每周全程 <b>{{gu .TotalWeekG}}</b>（成员的收发量为各窗口累计）</div>
{{else}}<div style="margin-top:6px">每个窗口每台预计消耗（上下行合计）<b>{{gu .PerWindowG}}</b> · 每周每台 <b>{{gu .PerWeekG}}</b>（成员的收发量为各窗口累计）</div>{{end}}
<div style="margin-top:8px">
{{if .Sess.ManualPaused}}
<form method="post" action="/chain" style="display:inline">
<input type="hidden" name="csrf" value="{{$.CSRF}}">
<input type="hidden" name="step" value="resume">
<input type="hidden" name="session_id" value="{{.Sess.ID}}">
<button class="btn" type="submit">继续</button>
</form>
{{else}}
<form method="post" action="/chain" style="display:inline">
<input type="hidden" name="csrf" value="{{$.CSRF}}">
<input type="hidden" name="step" value="pause">
<input type="hidden" name="session_id" value="{{.Sess.ID}}">
<button class="btn alt" type="submit">暂停</button>
</form>
{{end}}
<form method="post" action="/chain" style="display:inline" onsubmit="return confirm('停止并删除该流量链会话？删除后不再显示。')">
<input type="hidden" name="csrf" value="{{$.CSRF}}">
<input type="hidden" name="step" value="stop">
<input type="hidden" name="session_id" value="{{.Sess.ID}}">
<button class="btn alt" type="submit">停止并删除</button>
</form>
</div>
<table class="ct" style="margin-top:12px">
<tr><th>成员</th><th>角色</th><th>拨入地址</th><th>链状态</th><th>↓ 接收</th><th>↑ 发送</th></tr>
{{range .Rows}}<tr><td>{{.Name}}</td><td>{{.Role}}</td><td>{{if .Addr}}{{.Addr}}{{else}}-{{end}}</td><td>{{if .HasReport}}{{.State}}{{else}}无汇报{{end}}</td><td>{{gu .RXG}}</td><td>{{gu .TXG}}</td></tr>{{end}}
</table>
</div>
{{end}}
{{if .PrepError}}<div class="err">{{.PrepError}}</div>{{end}}
{{if and .Prepared (not .PrepError)}}
<div class="card" style="margin-bottom:18px;max-width:760px">
<h2 style="margin-top:0">确认传输量</h2>
<div>速率 <b>{{printf "%g" .PrepRate}} Mbps</b> · 窗口 <b>{{.PrepWindowText}}</b> · 重复 <b>{{.PrepWeekdayText}}</b> · 成员 {{len .PrepRows}} 台</div>
<div style="margin-top:4px">路径 {{.PrepPathText}}</div>
{{if eq .PrepMode "line"}}<div style="margin-top:6px">每个窗口：发起方发送 <b>{{gu .PrepEndWinG}}</b> · 末端接收 <b>{{gu .PrepEndWinG}}</b> · 中继每台（上下行合计）<b>{{gu .PrepPerWindowG}}</b> · 全程 <b>{{gu .PrepRingWinG}}</b>；每周全程 <b>{{gu .PrepRingWeekG}}</b></div>
{{else}}<div style="margin-top:6px">每个窗口每台消耗（上下行合计）<b>{{gu .PrepPerWindowG}}</b> · 全环 <b>{{gu .PrepRingWinG}}</b>；每周每台 <b>{{gu .PrepPerWeekG}}</b> · 全环 <b>{{gu .PrepRingWeekG}}</b></div>{{end}}
<div class="hint" style="margin-top:6px">计算口径：窗口内数据流以设定速率沿名单顺序传递，每台在它参与的方向上各过一份（速率 × 窗口时长）：环形时每台收、发各一份，每台每窗合计 = 2 × 速率 × 窗口时长；单向时发起方只发一份、末端只收一份、中继收发各一份。全程为各台之和；每周 = 每窗 × 勾选的星期数。确认后任务按表运行：若当前正处于所选窗口内，各客户端下一次汇报时（约 15 秒内）即开始传输。</div>
<table class="ct" style="margin-top:10px">
<tr><th>成员（按传输顺序）</th><th>角色</th><th>拨入地址</th><th>每窗预计</th><th>提示</th></tr>
{{range .PrepRows}}<tr><td>{{.Name}}</td><td>{{.Role}}</td><td>{{if .Addr}}{{.Addr}}{{else}}-{{end}}</td><td>{{gu .ExpectWin}}</td><td>{{if .Warn}}<span style="color:#fca5a5">{{.Warn}}</span>{{else}}就绪{{end}}</td></tr>{{end}}
</table>
{{if .PrepHasWarn}}<div class="hint" style="margin-top:8px;color:#fca5a5">有成员存在问题：缺地址的成员会被上一跳连不上、整条链会失败。请先到对应机器的「客户端」页启用流量链并填好公开地址，等它汇报一次后再开始。</div>{{end}}
<form method="post" action="/chain">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<input type="hidden" name="step" value="start">
<input type="hidden" name="rate_mbps" value="{{printf "%g" .PrepRate}}">
<input type="hidden" name="start_time" value="{{.PrepStart}}">
<input type="hidden" name="end_time" value="{{.PrepEnd}}">
{{range .PrepWeekdays}}<input type="hidden" name="weekday" value="{{.}}">{{end}}
<textarea name="members" style="display:none">{{.PrepMembers}}</textarea>
<button class="btn" type="submit">确认并开始</button>
</form>
</div>
{{end}}
<form method="post" action="/chain" class="card" style="max-width:760px">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<input type="hidden" name="step" value="prepare">
<label>速率（Mbps）</label>
<input type="number" step="any" min="0" name="rate_mbps" id="chRate" value="{{printf "%g" .DefaultRate}}">
<label>开始时间（24 小时制）</label>
<input type="time" name="start_time" id="chStart" value="{{.FormStart}}">
<label>结束时间（24 小时制；早于开始时间表示跨夜到次日）</label>
<input type="time" name="end_time" id="chEnd" value="{{.FormEnd}}">
<label>重复（星期）</label>
<div>{{range .WeekdayOpts}}<label style="display:inline-block;margin-right:12px"><input type="checkbox" name="weekday" value="{{.Val}}" {{if .Checked}}checked{{end}}>周{{.Label}}</label>{{end}}</div>
<label>成员顺序（每行一个节点名，或逗号分隔；第一个是发起方）</label>
<textarea name="members" id="chMembers" rows="6">{{.Order}}</textarea>
<div class="hint">把第一个节点再加到末尾 = 环形传输；不加 = 单向传输，末端节点只接收。</div>
<div class="hint">预计消耗（当前名单为 <b id="chMode">-</b>）：每个窗口发起方 <b id="chFirstWin">-</b> · 中继每台 <b id="chPerWindow">-</b> · 全程合计 <b id="chRingWindow">-</b>；每周全程 <b id="chRingWeek">-</b>（按当前名单估算，下一步确认页会按角色逐台列出）</div>
<button class="btn" type="submit">下一步：计算并确认</button>
</form>
<script>
function chFmt(g){if(!(g>0))return "0 G";if(g<1){var m=g*1024;return (m<10?m.toFixed(1):Math.round(m))+" M"}return (g<10?g.toFixed(2):g.toFixed(1))+" G"}
function chMin(id){var v=document.getElementById(id).value||"";var p=v.split(":");if(p.length!=2)return -1;return (parseInt(p[0],10)||0)*60+(parseInt(p[1],10)||0)}
function chCalc(){
 var rate=parseFloat(document.getElementById('chRate').value)||0;
 var s=chMin('chStart'),e=chMin('chEnd');
 var win=(s>=0&&e>=0)?(e-s+1440)%1440:0;
 var wd=document.querySelectorAll('input[name="weekday"]:checked').length;
 var lines=document.getElementById('chMembers').value.split(/[\n,]+/).map(function(x){return x.trim()}).filter(function(x){return x});
 var ring=lines.length>=3&&lines[lines.length-1]===lines[0];
 var n=ring?lines.length-1:lines.length;
 var unit=(rate*1e6/8)*(win*60)/Math.pow(1024,3);
 var total=unit*(ring?2*n:Math.max(0,2*n-2));
 document.getElementById('chMode').textContent=n<2?"-":(ring?"环形":"单向");
 document.getElementById('chFirstWin').textContent=chFmt(ring?2*unit:unit);
 document.getElementById('chPerWindow').textContent=chFmt(2*unit);
 document.getElementById('chRingWindow').textContent=chFmt(total);
 document.getElementById('chRingWeek').textContent=chFmt(total*wd);
}
['chRate','chStart','chEnd','chMembers'].forEach(function(id){var el=document.getElementById(id);el.addEventListener('input',chCalc);el.addEventListener('change',chCalc)});
document.querySelectorAll('input[name="weekday"]').forEach(function(el){el.addEventListener('change',chCalc)});
chCalc();
</script>`))

type chainView struct {
	chainPageData
	CSRF string
}

func renderChain(w http.ResponseWriter, s *session, d chainPageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	body := &strBuf{}
	if err := chainTmpl.Execute(body, chainView{d, s.CSRF}); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	fmt.Fprint(w, page("/chain", s.CSRF, body.s))
}

// ---------- generic message page ----------

func renderMessage(w http.ResponseWriter, s *session, title, bodyText string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, page("/", s.CSRF, `<h1>`+template.HTMLEscapeString(title)+`</h1><div class="card hint">`+template.HTMLEscapeString(bodyText)+`</div>`))
}

// strBuf is a tiny strings.Builder wrapper for template execution.
type strBuf struct{ s string }

func (b *strBuf) Write(p []byte) (int, error) {
	b.s += string(p)
	return len(p), nil
}
