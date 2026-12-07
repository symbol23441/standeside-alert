package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"standeside-alert/internal/envfile"
)

// setting is one variable of the env file the configuration page can edit. An
// empty value means "not set": the dispatcher uses Default.
type setting struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	Hint    string `json:"hint"`
	Default string `json:"default"`
	Group   string `json:"group"` // "common" | "retry" | "rotate"
	Kind    string `json:"kind"`  // "int" | "bool" | "tz"
	Unit    string `json:"unit"`
	Value   string `json:"value"`
}

// settings is every variable the basic-settings page edits, in page order. The
// defaults are the ones loadConfig uses.
var settings = []setting{
	{Key: "ALERT_TZ", Label: "时区", Hint: "消息里的时间按它显示，定期计数的整点和零点也按它对齐。留空则时间照原样显示、时段按 UTC", Default: "", Group: "common", Kind: "tz"},
	{Key: "ALERT_BATCH_MAX", Label: "每轮最多处理", Hint: "发送方每分钟跑一轮；超出的告警留到下一轮", Default: "500", Group: "common", Kind: "int", Unit: "条"},
	{Key: "ALERT_MIN_INTERVAL_MS", Label: "两条消息的间隔", Hint: "给限流的机器人留出间隔；0 表示不等待", Default: "0", Group: "common", Kind: "int", Unit: "毫秒"},
	{Key: "ALERT_MAX_MSG_BYTES", Label: "单条消息上限", Hint: "超过的部分截断并注明", Default: "4000", Group: "common", Kind: "int", Unit: "字节"},

	{Key: "ALERT_RETRY_MAX", Label: "最多重试", Hint: "一条消息发给一个渠道失败这么多次后放弃", Default: "10", Group: "retry", Kind: "int", Unit: "次"},
	{Key: "ALERT_RETRY_BACKOFF_SEC", Label: "首次重试等待", Hint: "之后每次翻倍", Default: "60", Group: "retry", Kind: "int", Unit: "秒"},
	{Key: "ALERT_RETRY_BACKOFF_MAX_SEC", Label: "重试等待上限", Hint: "", Default: "3600", Group: "retry", Kind: "int", Unit: "秒"},
	{Key: "ALERT_RETRY_QUEUE_MAX", Label: "每个渠道最多排队", Hint: "失败待重试的消息超过这个数时丢弃最旧的", Default: "500", Group: "retry", Kind: "int", Unit: "条"},
	{Key: "ALERT_FAIL_ALERT_AFTER", Label: "连续失败多少轮后自报", Hint: "发送方自己写一条 dispatch_failing 告警", Default: "10", Group: "retry", Kind: "int", Unit: "轮"},

	{Key: "ALERT_ROTATE", Label: "自动轮转告警文件", Hint: "关闭后交给外部工具（如 logrotate）", Default: "1", Group: "rotate", Kind: "bool"},
	{Key: "ALERT_ROTATE_MAX_BYTES", Label: "文件超过多大时轮转", Hint: "每天也会轮转一次", Default: "67108864", Group: "rotate", Kind: "int", Unit: "字节"},
	{Key: "ALERT_RETAIN_DAYS", Label: "旧文件保留", Hint: "", Default: "30", Group: "rotate", Kind: "int", Unit: "天"},
	{Key: "ALERT_COMPRESS", Label: "压缩旧文件", Hint: "", Default: "1", Group: "rotate", Kind: "bool"},
}

// fixedSetting is a value the page shows but does not edit: other programs
// depend on it, or changing it from the page could lock the page out.
type fixedSetting struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Hint  string `json:"hint"`
}

type settingsView struct {
	Items []setting      `json:"items"`
	Fixed []fixedSetting `json:"fixed"`
}

// settingsMu serialises a save's read-check-write of the env file together
// with channel saves, which write the same file.
var settingsMu = &channelMu

// handleSettingsGet lists the settings with the values the env file holds.
func handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	vals, ok := readChannelFile(w)
	if !ok {
		return
	}
	view := settingsView{}
	for _, s := range settings {
		s.Value = vals[s.Key]
		view.Items = append(view.Items, s)
	}
	view.Fixed = []fixedSetting{
		{"配置目录", os.Getenv(configDirKey), "全部配置都在这个目录，迁移时整个拷走"},
		{"告警文件", cfg.alertsFile, "写入方也往这里写。要换位置，需同时改配置文件和每个写入方的 ALERTS_FILE"},
		{"网页监听地址", webAddr, "在配置文件里改 ALERT_WEB_LISTEN"},
	}
	writeJSON(w, view)
}

// handleSettingsPut writes the values in the body to the env file. An empty
// value removes the variable, so the default applies again. Nothing is written
// unless every value checks out.
func handleSettingsPut(w http.ResponseWriter, r *http.Request) {
	path := channelFile(w)
	if path == "" {
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	var put struct {
		Values map[string]string `json:"values"`
	}
	if err := json.Unmarshal(body, &put); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	known := map[string]setting{}
	for _, s := range settings {
		known[s.Key] = s
	}
	changes := map[string]string{}
	for key, value := range put.Values {
		s, ok := known[key]
		if !ok {
			http.Error(w, fmt.Sprintf("%s is not a setting this page edits\n", key), http.StatusBadRequest)
			return
		}
		if err := checkSetting(s, value); err != nil {
			http.Error(w, fmt.Sprintf("%s：%v\n", s.Label, err), http.StatusBadRequest)
			return
		}
		changes[key] = value
	}
	settingsMu.Lock()
	defer settingsMu.Unlock()
	if err := envfile.UpdateFile(path, changes); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	// This process keeps serving previews and tests: let them see the new values.
	for key, value := range changes {
		os.Setenv(key, value)
	}
	loadConfig()
	w.WriteHeader(http.StatusNoContent)
}

// checkSetting reports why value cannot be saved for s. Empty is always fine.
func checkSetting(s setting, value string) error {
	if value == "" {
		return nil
	}
	switch s.Kind {
	case "int":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return fmt.Errorf("要填不小于 0 的整数")
		}
	case "bool":
		if value != "0" && value != "1" {
			return fmt.Errorf("只能是 0 或 1")
		}
	case "tz":
		if _, err := time.LoadLocation(value); err != nil {
			return fmt.Errorf("不认识的时区 %q，要写成 Asia/Shanghai 这样的名字", value)
		}
	}
	return nil
}
