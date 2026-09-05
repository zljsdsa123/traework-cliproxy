package quota

// 每日签到：在读取余额之前先确保当天的签到积分已领取。签到包是
// user_entitlement_pack_list 里的一个权益包，不先领的话 ent_usage 读出的余额
// 会少一块，冷却中的账号也无法被当天的签到积分救活。
//
// 节奏刻意跟随"积分查询"而不是"每个模型请求"：ensureDailyCheckin 只在
// probeCredits 真正出网读余额时被触发（凭据余额过期/未知、耗尽后的后台重探、
// 登录/token 刷新查卡），并用一个"每号每天至多一次"的本地日标记挡住同一天内的
// 重复调用。对照 traework2api：login.sh 登录后立即签到、scheduler 每天定时补签；
// 这里的交通触发是同一语义的等效形态——新登录的首查、以及每个新的一天里第一次
// 触发的余额探测，都会先把当天的签到积分领了，再读余额。

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/zljsdsa123/traework-cliproxy/internal/hostrpc"
	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
)

// checkinState 记录该凭据上一次向签到接口确认的本地日期。只需日期：
// checked_in / enable 的判定在当天那次 status 里完成，之后当天不再咨询上游。
type checkinState struct {
	day string // 本地日期 YYYYMMDD：当天已确认过（已签 / 不可签 / 尝试失败均算）
}

var checkinByAuth sync.Map // auth key(string) -> checkinState

func loadCheckinState(key string) (checkinState, bool) {
	if key == "" {
		return checkinState{}, false
	}
	value, ok := checkinByAuth.Load(key)
	if !ok {
		return checkinState{}, false
	}
	state, ok := value.(checkinState)
	if !ok {
		checkinByAuth.Delete(key)
		return checkinState{}, false
	}
	return state, true
}

// ensureDailyCheckin claims today's free check-in credits for sa when today has
// not been resolved yet. It must be called while the caller holds the per-key
// probe lock (probeCredits does), so concurrent probes collapse onto a single
// status/claim pair.
//
// Best effort and fail-open: any failure only advances the once-per-day marker,
// so a flaky sign-in API can neither delay the balance read that follows nor
// retry-spam the upstream within the same day.
func ensureDailyCheckin(sa *trae.StoredAuth, key string) {
	if key == "" || sa == nil {
		return
	}
	today := time.Now().Format("20060102")
	if state, ok := loadCheckinState(key); ok && state.day == today {
		return
	}
	// 与积分探测同一份出网腿：按凭据生效代理（无 meta → EffectiveProxy 回退
	// 凭据文件 proxy_url / 系统代理），短超时 JSON client，UgHeaders。
	client := &http.Client{
		Timeout:   probeTimeout,
		Transport: trae.Transport(trae.EffectiveProxy(nil, sa)),
	}
	post := func(endpoint string) ([]byte, error) {
		return trae.DoJSON(client, http.MethodPost, trae.UgHost+endpoint, []byte("{}"), func(r *http.Request) {
			trae.UgHeaders(r, sa)
		})
	}
	// mark 无论结果如何都推进到"今天已处理"，防止同一天反复出网。
	mark := func() { checkinByAuth.Store(key, checkinState{day: today}) }

	data, errStatus := post(trae.EpCheckinStatus)
	if errStatus != nil {
		hostrpc.Log("debug", "traework: checkin status failed", map[string]any{"error": errStatus.Error()})
		mark()
		return
	}
	var status struct {
		CheckedIn bool `json:"checked_in"`
		Enable    bool `json:"enable"`
	}
	if errUnmarshal := json.Unmarshal(data, &status); errUnmarshal != nil {
		hostrpc.Log("debug", "traework: checkin status parse failed", map[string]any{"error": errUnmarshal.Error()})
		mark()
		return
	}
	// 今天已签过，或该账号的签到不可用（enable=false）→ 无需 claim。
	if status.CheckedIn || !status.Enable {
		mark()
		return
	}
	if _, errClaim := post(trae.EpCheckinClaim); errClaim != nil {
		hostrpc.Log("debug", "traework: checkin claim failed", map[string]any{"error": errClaim.Error()})
	}
	mark()
}
