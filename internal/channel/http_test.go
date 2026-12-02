package channel

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// One row per HTTP channel: the minimum config, the request it must build, and the
// replies that mean accepted and rejected. Adding an HTTP channel = adding a row.

const line = `{"src":"t","msg":"磁盘满 @everyone"}`

type httpCase struct {
	env   Env    // config besides ALERT_CHANNEL
	url   string // request URL must start with this
	ok    string // reply body meaning accepted
	bad   string // reply body meaning rejected with HTTP 200; "" when only non-2xx fails
	check func(t *testing.T, r request)
}

var httpCases = map[string]httpCase{
	"feishu": {
		env: Env{"ALERT_FEISHU_WEBHOOK": "hook-token", "ALERT_FEISHU_SECRET": "s"},
		url: "https://open.feishu.cn/open-apis/bot/v2/hook/hook-token",
		ok:  `{"code":0}`, bad: `{"code":19021,"msg":"sign match fail"}`,
		check: func(t *testing.T, r request) {
			m := r.json(t)
			want(t, dig(m, "msg_type"), "text")
			want(t, dig(m, "content", "text"), line)
			want(t, dig(m, "sign"), feishuSign(dig(m, "timestamp").(string), "s"))
		},
	},
	"dingtalk": {
		env: Env{"ALERT_DINGTALK_WEBHOOK": "https://oapi.dingtalk.com/robot/send?access_token=tk", "ALERT_DINGTALK_SECRET": "s"},
		url: "https://oapi.dingtalk.com/robot/send?access_token=tk&timestamp=",
		ok:  `{"errcode":0}`, bad: `{"errcode":310000}`,
		check: func(t *testing.T, r request) {
			q := r.query(t)
			want(t, q.Get("sign"), dingtalkSign(q.Get("timestamp"), "s"))
			want(t, dig(r.json(t), "text", "content"), line)
		},
	},
	"wecom": {
		env: Env{"ALERT_WECOM_WEBHOOK": "k"},
		url: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=k",
		ok:  `{"errcode":0,"errmsg":"ok"}`, bad: `{"errcode":93000}`,
		check: func(t *testing.T, r request) {
			want(t, dig(r.json(t), "msgtype"), "text")
			want(t, dig(r.json(t), "text", "content"), line)
		},
	},
	"slack": {
		env: Env{"ALERT_SLACK_WEBHOOK": "https://hooks.slack.com/services/T/B/x"},
		url: "https://hooks.slack.com/services/T/B/x",
		ok:  "ok",
		check: func(t *testing.T, r request) {
			want(t, dig(r.json(t), "text"), line)
		},
	},
	"discord": {
		env: Env{"ALERT_DISCORD_WEBHOOK": "https://discord.com/api/webhooks/1/x"},
		url: "https://discord.com/api/webhooks/1/x",
		check: func(t *testing.T, r request) {
			want(t, dig(r.json(t), "content"), line)
			if p := dig(r.json(t), "allowed_mentions", "parse"); p == nil || len(p.([]any)) != 0 {
				t.Errorf("mentions not disabled: %s", r.Body)
			}
		},
	},
	"teams": {
		env: Env{"ALERT_TEAMS_WEBHOOK": "https://prod.westus.logic.azure.com/workflows/x"},
		url: "https://prod.westus.logic.azure.com/workflows/x",
		check: func(t *testing.T, r request) {
			m := r.json(t)
			want(t, dig(m, "attachments", 0, "contentType"), "application/vnd.microsoft.card.adaptive")
			want(t, dig(m, "attachments", 0, "content", "body", 0, "text"), line)
		},
	},
	"googlechat": {
		env: Env{"ALERT_GOOGLECHAT_WEBHOOK": "https://chat.googleapis.com/v1/spaces/S/messages?key=k&token=t"},
		url: "https://chat.googleapis.com/v1/spaces/S/messages?key=k&token=t",
		ok:  `{"name":"spaces/S/messages/1"}`,
		check: func(t *testing.T, r request) {
			want(t, dig(r.json(t), "text"), line)
		},
	},
	"telegram": {
		env: Env{"ALERT_TELEGRAM_TOKEN": "123:abc", "ALERT_TELEGRAM_CHAT_ID": "-100"},
		url: "https://api.telegram.org/bot123:abc/sendMessage",
		ok:  `{"ok":true}`, bad: `{"ok":false,"description":"chat not found"}`,
		check: func(t *testing.T, r request) {
			want(t, dig(r.json(t), "chat_id"), "-100")
			want(t, dig(r.json(t), "text"), line)
		},
	},
	"ntfy": {
		env: Env{"ALERT_NTFY_TOPIC": "ops alerts", "ALERT_NTFY_TOKEN": "tk", "ALERT_NTFY_PRIORITY": "high"},
		url: "https://ntfy.sh/ops%20alerts",
		ok:  `{"id":"x"}`,
		check: func(t *testing.T, r request) {
			want(t, string(r.Body), line)
			want(t, r.Header.Get("Authorization"), "Bearer tk")
			want(t, r.Header.Get("Priority"), "high")
		},
	},
	"gotify": {
		env: Env{"ALERT_GOTIFY_URL": "https://gotify.example/", "ALERT_GOTIFY_TOKEN": "tk", "ALERT_GOTIFY_PRIORITY": "8"},
		url: "https://gotify.example/message",
		ok:  `{"id":1}`,
		check: func(t *testing.T, r request) {
			want(t, r.Header.Get("X-Gotify-Key"), "tk")
			want(t, dig(r.json(t), "message"), line)
			want(t, dig(r.json(t), "priority"), float64(8))
		},
	},
	"bark": {
		env: Env{"ALERT_BARK_KEY": "dev"},
		url: "https://api.day.app/push",
		ok:  `{"code":200,"message":"success"}`, bad: `{"code":400,"message":"failed to get device token"}`,
		check: func(t *testing.T, r request) {
			want(t, dig(r.json(t), "device_key"), "dev")
			want(t, dig(r.json(t), "body"), line)
		},
	},
	"aliyunvoice": {
		env: Env{"ALERT_ALIYUN_ACCESS_KEY_ID": "id", "ALERT_ALIYUN_ACCESS_KEY_SECRET": "sk",
			"ALERT_ALIYUN_VOICE_TTS_CODE": "TTS_1", "ALERT_ALIYUN_VOICE_CALLED": "13800000000", "ALERT_VOICE_PARAMS": "who=src,msg"},
		url: "https://dyvmsapi.aliyuncs.com/",
		ok:  `{"Code":"OK","CallId":"c"}`, bad: `{"Code":"isv.BUSINESS_LIMIT_CONTROL","Message":"limit"}`,
		check: func(t *testing.T, r request) {
			f, _ := url.ParseQuery(string(r.Body))
			want(t, f.Get("Action")+" "+f.Get("TtsCode")+" "+f.Get("CalledNumber"), "SingleCallByTts TTS_1 13800000000")
			want(t, f.Get("TtsParam"), `{"msg":"磁盘满 @everyone","who":"t"}`)
			sig := f.Get("Signature")
			f.Del("Signature")
			want(t, sig, aliyunSign("POST", f, "sk"))
		},
	},
	"tencentvms": {
		env: Env{"ALERT_TENCENT_SECRET_ID": "AKID", "ALERT_TENCENT_SECRET_KEY": "sk", "ALERT_TENCENT_VMS_APPID": "1400",
			"ALERT_TENCENT_VMS_TEMPLATE_ID": "99", "ALERT_TENCENT_VMS_CALLED": "13800000000", "ALERT_VOICE_PARAMS": "src,msg"},
		url: "https://vms.tencentcloudapi.com/",
		ok:  `{"Response":{"SendStatus":{"CallId":"c"},"RequestId":"r"}}`,
		bad: `{"Response":{"Error":{"Code":"AuthFailure.SignatureFailure","Message":"x"},"RequestId":"r"}}`,
		check: func(t *testing.T, r request) {
			m := r.json(t)
			want(t, dig(m, "TemplateId"), "99")
			want(t, dig(m, "VoiceSdkAppid"), "1400")
			want(t, dig(m, "CalledNumber"), "+8613800000000")
			want(t, dig(m, "TemplateParamSet", 0), "t")
			want(t, dig(m, "TemplateParamSet", 1), "磁盘满 @everyone")
			want(t, r.Header.Get("X-TC-Action"), "SendTtsVoice")
			ts, _ := strconv.ParseInt(r.Header.Get("X-TC-Timestamp"), 10, 64)
			want(t, r.Header.Get("Authorization"),
				tc3Authorization("AKID", "sk", "vms", tencentVMSHost, r.Header.Get("Content-Type"), ts, r.Body))
		},
	},
	"webhook": {
		env: Env{"ALERT_WEBHOOK_URL": "https://hooks.example/alert"},
		url: "https://hooks.example/alert",
		check: func(t *testing.T, r request) {
			want(t, dig(r.json(t), "text"), line)
		},
	},
}

func TestHTTPChannels(t *testing.T) {
	for name, tc := range httpCases {
		t.Run(name, func(t *testing.T) {
			env := Env{"ALERT_CHANNEL": name}
			for k, v := range tc.env {
				env[k] = v
			}
			c := mustGet(t, env)

			reqs := fake(t, 200, tc.ok)
			if err := c.Send(line); err != nil {
				t.Fatalf("accepted reply: %v", err)
			}
			if len(*reqs) != 1 {
				t.Fatalf("sent %d requests", len(*reqs))
			}
			r := (*reqs)[0]
			if !strings.HasPrefix(r.URL, tc.url) {
				t.Errorf("URL %s, want prefix %s", r.URL, tc.url)
			}
			tc.check(t, r)

			if tc.bad != "" {
				fake(t, 200, tc.bad)
				wantChannelError(t, c.Send(line))
			}
			fake(t, 500, "boom")
			wantChannelError(t, c.Send(line))
		})
	}
}

// Every HTTP channel needs a row above.
func TestEveryHTTPChannelHasACase(t *testing.T) {
	for _, name := range Names() {
		if _, ok := httpCases[name]; !ok && name != "file" && name != "exec" && name != "email" {
			t.Errorf("no httpCases row for channel %q", name)
		}
	}
}

func TestFeishuWithoutCodeIsAccepted(t *testing.T) {
	fake(t, 200, `{"StatusCode":0}`)
	if err := mustGet(t, Env{"ALERT_CHANNEL": "feishu", "ALERT_FEISHU_WEBHOOK": "x"}).Send("x"); err != nil {
		t.Fatal(err)
	}
}

func TestDingtalkUnsignedKeepsURL(t *testing.T) {
	reqs := fake(t, 200, `{"errcode":0}`)
	if err := mustGet(t, Env{"ALERT_CHANNEL": "dingtalk", "ALERT_DINGTALK_WEBHOOK": "tk"}).Send("x"); err != nil {
		t.Fatal(err)
	}
	want(t, (*reqs)[0].URL, "https://oapi.dingtalk.com/robot/send?access_token=tk")
}

func TestLongTextIsClippedToServiceLimit(t *testing.T) {
	long := strings.Repeat("告", 3000) // 9000 bytes
	for name, env := range map[string]Env{
		"wecom":   {"ALERT_WECOM_WEBHOOK": "k"},
		"discord": {"ALERT_DISCORD_WEBHOOK": "https://d/x"},
	} {
		reqs := fake(t, 200, `{"errcode":0}`)
		env["ALERT_CHANNEL"] = name
		if err := mustGet(t, env).Send(long); err != nil {
			t.Fatal(err)
		}
		m := (*reqs)[0].json(t)
		if s, _ := dig(m, "text", "content").(string); name == "wecom" && len(s) != 2046 {
			t.Errorf("wecom: %d bytes", len(s))
		}
		if s, _ := dig(m, "content").(string); name == "discord" && len([]rune(s)) != 2000 {
			t.Errorf("discord: %d runes", len([]rune(s)))
		}
	}
}

func TestServicesWithServerSetting(t *testing.T) {
	for name, tc := range map[string]struct {
		env Env
		url string
	}{
		"ntfy":     {Env{"ALERT_NTFY_TOPIC": "a", "ALERT_NTFY_SERVER": "https://ntfy.internal/"}, "https://ntfy.internal/a"},
		"bark":     {Env{"ALERT_BARK_KEY": "k", "ALERT_BARK_SERVER": "https://bark.internal"}, "https://bark.internal/push"},
		"telegram": {Env{"ALERT_TELEGRAM_TOKEN": "t", "ALERT_TELEGRAM_CHAT_ID": "1", "ALERT_TELEGRAM_API": "https://tg.proxy/"}, "https://tg.proxy/bott/sendMessage"},
	} {
		reqs := fake(t, 200, `{"code":200,"ok":true}`)
		tc.env["ALERT_CHANNEL"] = name
		if err := mustGet(t, tc.env).Send("x"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want(t, (*reqs)[0].URL, tc.url)
	}
}

// ---------------------------------------------------------------- helpers

func (r request) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.Body, &m); err != nil {
		t.Fatalf("body is not a JSON object: %s", r.Body)
	}
	return m
}

func (r request) query(t *testing.T) url.Values {
	t.Helper()
	u, err := url.Parse(r.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

// dig walks decoded JSON by object key (string) or array index (int); nil if absent.
func dig(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			a, _ := v.([]any)
			if k >= len(a) {
				return nil
			}
			v = a[k]
		}
	}
	return v
}

func want(t *testing.T, got, expected any) {
	t.Helper()
	if got != expected {
		t.Errorf("got %v, want %v", got, expected)
	}
}
