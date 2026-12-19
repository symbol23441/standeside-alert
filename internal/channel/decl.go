package channel

// Var is one environment variable a channel reads. The configuration page builds
// a channel's card from this list, so a variable the code reads and this list
// omits cannot be set from the page. The completeness test keeps the two in step.
type Var struct {
	Name     string // ALERT_* name
	Desc     string // Chinese description shown next to the input
	Required bool   // empty is an error for this channel
	Secret   bool   // a credential: the page shows it as a password
	Default  string // value used when the variable is unset; empty means no default
	// Internal is set by the program, never by the page. It still counts as
	// declared for the completeness test, but it is not shown and not writable.
	Internal bool
	// Shared is read by every instance of a channel: an instance's own _<id>
	// value wins, the bare name is the fallback. Other variables have no fallback.
	Shared bool
}

// Group is one row of the channel picker. Order is the order shown.
type Group struct {
	Name     string   `json:"name"`
	Channels []string `json:"channels"`
}

// Groups is how the page groups the channel picker.
var Groups = []Group{
	{Name: "本地", Channels: []string{"file", "exec"}},
	{Name: "群机器人", Channels: []string{"feishu", "dingtalk", "wecom", "slack", "discord", "teams", "googlechat", "telegram"}},
	{Name: "手机推送", Channels: []string{"ntfy", "gotify", "bark"}},
	{Name: "电话", Channels: []string{"aliyunvoice", "tencentvms"}},
	{Name: "通用", Channels: []string{"email", "webhook"}},
}

// httpTimeout is read by every channel that talks over the network, through base.
var httpTimeout = Var{Name: "ALERT_HTTP_TIMEOUT", Desc: "请求超时（秒）；邮件会话和 exec 命令上限是它的 3 倍", Default: "10", Shared: true}

// voiceVars are the variables both phone-call channels share. ALERT_TEST_SEND is
// set by --test and by the page's test button; it is not something to type in.
var voiceVars = []Var{
	{Name: "ALERT_VOICE_MATCH", Desc: "哪些告警打电话，如 phone_call=true；留空则每行都打"},
	{Name: "ALERT_VOICE_PARAMS", Desc: "模板变量，按顺序填告警字段，如 src,code=exit_code"},
	{Name: "ALERT_VOICE_PARAM_MAX", Desc: "每个模板变量最多多少字，超出截断", Default: "20"},
	{Name: "ALERT_VOICE_MIN_INTERVAL_SEC", Desc: "两次电话至少间隔多少秒，0 为不限", Default: "600"},
	{Name: "ALERT_VOICE_PLAY_TIMES", Desc: "模板播放遍数", Default: "2"},
	{Name: "ALERT_TEST_SEND", Desc: "为 1 时跳过匹配和间隔，只在测试发送时由程序设置", Internal: true},
	httpTimeout,
}

// declarations is each channel's own variables, in the order a card shows them.
// Shared variables are repeated: a card lists everything that one channel reads.
var declarations = map[string][]Var{
	"file": {
		{Name: "ALERT_SENT_LOG", Desc: "追加到哪个文件；留空则写到告警文件同目录的 alerts-sent.log"},
	},
	"exec": {
		{Name: "ALERT_EXEC_COMMAND", Desc: "用 sh -c 执行的命令，告警行从 stdin 和 $ALERT_TEXT 传入", Required: true},
		httpTimeout,
	},
	"webhook": {
		{Name: "ALERT_WEBHOOK_URL", Desc: "接收 POST {\"text\": 告警行} 的地址，2xx 即成功", Required: true},
		httpTimeout,
	},
	"feishu": {
		{Name: "ALERT_FEISHU_WEBHOOK", Desc: "飞书群机器人的 webhook 地址，或只填地址末尾的 token", Required: true, Secret: true},
		{Name: "ALERT_FEISHU_SECRET", Desc: "签名校验密钥；机器人没开签名校验就留空", Secret: true},
		httpTimeout,
	},
	"dingtalk": {
		{Name: "ALERT_DINGTALK_WEBHOOK", Desc: "钉钉群机器人的 webhook 地址，或只填 access_token", Required: true, Secret: true},
		{Name: "ALERT_DINGTALK_SECRET", Desc: "加签密钥；机器人没开加签就留空", Secret: true},
		httpTimeout,
	},
	"wecom": {
		{Name: "ALERT_WECOM_WEBHOOK", Desc: "企业微信群机器人的 webhook 地址，或只填 key", Required: true, Secret: true},
		httpTimeout,
	},
	"slack": {
		{Name: "ALERT_SLACK_WEBHOOK", Desc: "Slack incoming webhook 地址", Required: true, Secret: true},
		httpTimeout,
	},
	"discord": {
		{Name: "ALERT_DISCORD_WEBHOOK", Desc: "Discord 频道 webhook 地址", Required: true, Secret: true},
		httpTimeout,
	},
	"teams": {
		{Name: "ALERT_TEAMS_WEBHOOK", Desc: "Teams Workflows webhook 地址", Required: true, Secret: true},
		httpTimeout,
	},
	"googlechat": {
		{Name: "ALERT_GOOGLECHAT_WEBHOOK", Desc: "Google Chat 空间 webhook 地址", Required: true, Secret: true},
		httpTimeout,
	},
	"telegram": {
		{Name: "ALERT_TELEGRAM_TOKEN", Desc: "Bot API 的 token", Required: true, Secret: true},
		{Name: "ALERT_TELEGRAM_CHAT_ID", Desc: "接收消息的 chat id", Required: true},
		{Name: "ALERT_TELEGRAM_API", Desc: "Bot API 地址；连不上官方地址时填代理或自建地址", Default: "https://api.telegram.org"},
		httpTimeout,
	},
	"ntfy": {
		{Name: "ALERT_NTFY_TOPIC", Desc: "ntfy 话题名", Required: true},
		{Name: "ALERT_NTFY_SERVER", Desc: "ntfy 服务器；自建时改成自己的地址", Default: "https://ntfy.sh"},
		{Name: "ALERT_NTFY_TOKEN", Desc: "话题设了访问控制时的令牌", Secret: true},
		{Name: "ALERT_NTFY_PRIORITY", Desc: "优先级，1 到 5，或 urgent 等名字"},
		httpTimeout,
	},
	"gotify": {
		{Name: "ALERT_GOTIFY_URL", Desc: "Gotify 服务器地址", Required: true},
		{Name: "ALERT_GOTIFY_TOKEN", Desc: "应用令牌", Required: true, Secret: true},
		{Name: "ALERT_GOTIFY_PRIORITY", Desc: "优先级，整数"},
		httpTimeout,
	},
	"bark": {
		{Name: "ALERT_BARK_KEY", Desc: "Bark 设备密钥", Required: true, Secret: true},
		{Name: "ALERT_BARK_SERVER", Desc: "Bark 服务器；自建时改成自己的地址", Default: "https://api.day.app"},
		httpTimeout,
	},
	"aliyunvoice": append([]Var{
		{Name: "ALERT_ALIYUN_ACCESS_KEY_ID", Desc: "阿里云 AccessKey ID", Required: true, Secret: true},
		{Name: "ALERT_ALIYUN_ACCESS_KEY_SECRET", Desc: "阿里云 AccessKey Secret", Required: true, Secret: true},
		{Name: "ALERT_ALIYUN_VOICE_TTS_CODE", Desc: "已审核的语音模板编号", Required: true},
		{Name: "ALERT_ALIYUN_VOICE_CALLED", Desc: "被叫号码", Required: true},
		{Name: "ALERT_ALIYUN_VOICE_SHOW_NUMBER", Desc: "来电显示号码；控制台不要求时留空"},
	}, voiceVars...),
	"tencentvms": append([]Var{
		{Name: "ALERT_TENCENT_SECRET_ID", Desc: "腾讯云 SecretId", Required: true, Secret: true},
		{Name: "ALERT_TENCENT_SECRET_KEY", Desc: "腾讯云 SecretKey", Required: true, Secret: true},
		{Name: "ALERT_TENCENT_VMS_APPID", Desc: "语音应用的 SdkAppid", Required: true},
		{Name: "ALERT_TENCENT_VMS_TEMPLATE_ID", Desc: "已审核的语音模板编号", Required: true},
		{Name: "ALERT_TENCENT_VMS_CALLED", Desc: "被叫号码，不带 +86 时自动补上", Required: true},
		{Name: "ALERT_TENCENT_VMS_REGION", Desc: "接口地域", Default: "ap-guangzhou"},
	}, voiceVars...),
	"email": {
		{Name: "ALERT_SMTP_HOST", Desc: "SMTP 服务器地址", Required: true},
		{Name: "ALERT_EMAIL_TO", Desc: "收件人，多个用逗号分隔", Required: true},
		{Name: "ALERT_SMTP_PORT", Desc: "端口", Default: "587"},
		{Name: "ALERT_SMTP_TLS", Desc: "加密方式：starttls、ssl 或 none", Default: "starttls"},
		{Name: "ALERT_SMTP_USER", Desc: "登录账号，一般是完整邮箱地址"},
		{Name: "ALERT_SMTP_PASSWORD", Desc: "密码或授权码", Secret: true},
		{Name: "ALERT_EMAIL_FROM", Desc: "发件人；留空则用登录账号"},
		{Name: "ALERT_EMAIL_SUBJECT_PREFIX", Desc: "主题前缀", Default: "[alert] "},
		httpTimeout,
	},
}

// Declarations returns the variables channel name reads, or nil when name is
// not a channel. The slice is the one the page shows, so a caller must not
// change it.
func Declarations(name string) []Var {
	return declarations[name]
}

// Vars is Declarations for callers that hold on to the list: it reports
// whether name is a channel type and returns a copy of its variables, which
// the caller may keep, sort or change. The config package validates saved
// channel parameters against it, so a parameter channels.json names and a
// declaration omits cannot be saved.
func Vars(name string) ([]Var, bool) {
	decl, ok := declarations[name]
	if !ok {
		return nil, false
	}
	out := make([]Var, len(decl))
	copy(out, decl)
	return out, true
}
