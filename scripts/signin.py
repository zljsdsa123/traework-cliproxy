#!/usr/bin/env python3
"""TRAE 每日签到自动领取脚本（面向 CPA 落盘的凭据）。

读取 CLIProxyAPI（下称 CPA）为 traework provider 落盘的认证文件，调用 TRAE
签到接口自动领取每日积分。与 workbuddy-cliproxy/scripts/signin.py 同构：CPA
登录后凭据存为 `$HOME/.cli-proxy-api/trae-*.json`，本脚本直接读它，无需额外登录。

接口（路径与插件 internal/trae/const.go 同源，实测可用）：
  POST {UgHost}/trae/api/v2/ug/checkin_credits/status  查询签到状态
  POST {UgHost}/trae/api/v2/ug/checkin_credits/claim   领取今日积分

响应契约（status 返回）：
  - {"checked_in": true}  : 今日已签
  - {"enable": false}     : 签到活动未开启/不可用
  - 登录失效 : HTTP 401/403，需重新在 CPA 面板登录 TRAE

鉴权头（UgHeaders 逐条）：
  Authorization: Cloud-IDE-JWT <accessToken>
  X-User-Region: CN
  X-Device-Id:  <deviceId>
  User-Agent:   Trae/0.1.43

凭据文件由 CPA 登录后自动写入。按顺序探测：环境变量 TRAE_AUTH_DIR / --dir →
CLIPROXY 数据目录（Linux/macOS: $CLIPROXY_HOME 或 $HOME/.cli-proxy-api；
Windows: %LOCALAPPDATA%\\cli-proxy-api 或 %APPDATA%\\cli-proxy-api）→ 常见兜底。
任何模式下都不会打印令牌，可安全分享。

用法：
  python signin.py auto            # 每日自动化：逐个签到全部账号，stdout 一行 JSON
  python signin.py silent          # 同 auto，但结果追加写 scripts/signin.log（配 cron 静默）
  python signin.py status          # 仅查签到状态（调试）
  python signin.py claim           # 仅领取签到（调试，幂等）
  python signin.py all             # 查签到状态 + 领取（调试）
  python signin.py auto --dir DIR  # 指定凭据目录
"""

import argparse
import json
import os
import ssl
import sys
import urllib.error
import urllib.request
from datetime import datetime

DEFAULT_ENDPOINT = "https://api.trae.cn"
IDE_VERSION = "0.1.43"
# CPA 数据目录里 TRAE 认证文件的相对 glob。一个账号一文件（trae-{uid}.json）。
AUTH_GLOB = "trae-*.json"
# 签到接口路径；与 internal/trae/const.go（EpCheckinStatus/EpCheckinClaim）同源。
EP_CHECKIN_STATUS = "/trae/api/v2/ug/checkin_credits/status"
EP_CHECKIN_CLAIM = "/trae/api/v2/ug/checkin_credits/claim"


def _cli_proxy_dirs():
    """返回候选 CPA 数据目录（数据根 → 各平台常见位置）。"""
    out = []
    home = os.path.expanduser("~")
    for var in ("CLIPROXY_HOME", "CLIPROXY_DATA_DIR"):
        v = os.environ.get(var)
        if v:
            out.append(v)
    out += [
        os.path.join(home, ".cli-proxy-api"),
        os.path.join(os.environ.get("LOCALAPPDATA", os.path.join(home, "AppData", "Local")), "cli-proxy-api"),
        os.path.join(os.environ.get("APPDATA", os.path.join(home, "AppData", "Roaming")), "cli-proxy-api"),
    ]
    return out


def find_auth_files(override=None):
    """探测 CPA 落盘的 trae 认证文件，支持 `--dir` 或环境变量覆盖。"""
    if override:
        base = os.path.expanduser(override)
        hits = [os.path.join(base, AUTH_GLOB)]
    else:
        env = os.environ.get("TRAE_AUTH_DIR")
        bases = [os.path.expanduser(env)] if env else _cli_proxy_dirs()
        hits = [os.path.join(b, AUTH_GLOB) for b in bases]
    for pat in hits:
        files = sorted(__import__("glob").glob(pat))
        if files:
            return files
    return []


def load_session(auth_file):
    with open(auth_file, "r", encoding="utf-8") as f:
        return json.load(f)


def build_headers(session):
    auth = session.get("auth") or {}
    token = auth.get("accessToken")
    # CPA 会把禁用标记写在凭据顶层；禁用的凭据不签（与插件 Gate 对不可用凭据
    # 的处理一致）。
    if session.get("disabled"):
        raise ValueError("DISABLED: 该凭据已被禁用，跳过签到")
    if not token:
        raise ValueError("NO_SESSION: 本地未找到有效登录会话（缺 accessToken）")
    headers = {
        "Accept": "application/json",
        "Content-Type": "application/json",
        "Authorization": "Cloud-IDE-JWT %s" % token,
        "X-User-Region": "CN",
        "User-Agent": "Trae/%s" % IDE_VERSION,
    }
    if auth.get("deviceId"):
        headers["X-Device-Id"] = auth["deviceId"]
    return headers


def _request(url, headers, method="GET", payload=None):
    body = None
    if payload is not None:
        body = json.dumps(payload).encode("utf-8")
    req = urllib.request.Request(url, data=body, headers=headers, method=method)
    ctx = ssl.create_default_context()
    try:
        with urllib.request.urlopen(req, timeout=30, context=ctx) as resp:
            raw = resp.read().decode("utf-8")
            try:
                return resp.status, json.loads(raw)
            except Exception:
                return resp.status, {"raw": raw[:500]}
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", "replace")
        try:
            return e.code, json.loads(raw)
        except Exception:
            return e.code, {"raw": raw[:500]}
    except urllib.error.URLError as e:
        return -1, {"error": str(e.reason)}
    except Exception as e:
        return -1, {"error": str(e)}


def post(url, headers, payload=None):
    return _request(url, headers, method="POST", payload=payload)


def status_report(status):
    """status 响应 → 归一后的字典（字段可缺省，返回 None 即不参与汇总）。"""
    out = {}
    for k in ("checked_in", "enable", "credits"):
        if k in status:
            out[k] = status[k]
    return out


def run_one(auth_file, action):
    """针对单个凭据文件执行签到流程，返回 JSON 字符串汇报。"""
    session = load_session(auth_file)
    try:
        headers = build_headers(session)
    except ValueError as e:
        return json.dumps({
            "file": os.path.basename(auth_file),
            "result": "NO_SESSION",
            "report": str(e),
        }, ensure_ascii=False)
    endpoint = DEFAULT_ENDPOINT
    uid = (session.get("account") or {}).get("uid", "")

    base = {"file": os.path.basename(auth_file), "uid": uid}

    if action == "status":
        scode, sbody = post(endpoint + EP_CHECKIN_STATUS, headers)
        return json.dumps(dict(base, step="status", http=scode, body=sbody), ensure_ascii=False)

    if action == "claim":
        ccode, cbody = post(endpoint + EP_CHECKIN_CLAIM, headers)
        return json.dumps(dict(base, step="claim", http=ccode, body=cbody), ensure_ascii=False)

    if action == "all":
        scode, sbody = post(endpoint + EP_CHECKIN_STATUS, headers)
        ccode, cbody = post(endpoint + EP_CHECKIN_CLAIM, headers)
        return json.dumps(dict(base, step_all=True, status_http=scode, status_body=sbody,
                               claim_http=ccode, claim_body=cbody), ensure_ascii=False)

    # auto / silent：查状态 → 未签才 claim
    return run_auto(auth_file, base, headers, endpoint)


def run_auto(auth_file, base, headers, endpoint):
    scode, sbody = post(endpoint + EP_CHECKIN_STATUS, headers)

    if scode in (401, 403):
        return json.dumps(dict(base, result="NO_SESSION",
                               report="登录态已失效（HTTP %s），请重新登录 TRAE" % scode,
                               http=scode), ensure_ascii=False)
    if not (200 <= scode < 300):
        return json.dumps(dict(base, result="ERROR",
                               report="签到接口返回异常（HTTP %s）" % scode,
                               http=scode, status_body=sbody), ensure_ascii=False)

    status = sbody if isinstance(sbody, dict) else {}

    if status.get("enable") is False:
        return json.dumps(dict(base, result="INACTIVE",
                               report="签到活动未开启"), ensure_ascii=False)

    if status.get("checked_in") is True:
        extra = ""
        if status.get("credits") is not None:
            extra = "（今日额度 +%s）" % status["credits"]
        return json.dumps(dict(base, result="ALREADY",
                               report="今日已签过" + extra,
                               checked_in=True, credits=status.get("credits")),
                          ensure_ascii=False)

    ccode, cbody = post(endpoint + EP_CHECKIN_CLAIM, headers)

    if ccode in (401, 403):
        return json.dumps(dict(base, result="NO_SESSION",
                               report="登录态已失效（HTTP %s），请重新登录 TRAE" % ccode,
                               http=ccode), ensure_ascii=False)

    # claim 成功幂等：命中"今日已签"也按 OK 汇报（服务端判定已领取）。
    if (200 <= ccode < 300) or _is_already_checked_in(cbody):
        return json.dumps(dict(base, result="OK",
                               report="签到完成",
                               http=ccode, claim_body=cbody), ensure_ascii=False)

    return json.dumps(dict(base, result="ERROR",
                           report="领取失败（HTTP %s）：%s" % (ccode, short_body(cbody)),
                           http=ccode, claim_body=cbody), ensure_ascii=False)


def _is_already_checked_in(cbody):
    """领取接口返回是否表示"今日已签"（兼容 null 与 400+「已签到」）。"""
    if cbody is None:
        return True
    if isinstance(cbody, dict):
        msg = cbody.get("msg") or cbody.get("message") or ""
        if "已签" in msg or "already check" in msg.lower():
            return True
    return False


def short_body(obj, n=200):
    try:
        s = json.dumps(obj, ensure_ascii=False) if obj is not None else "empty"
    except Exception:
        s = str(obj)
    return s[:n]


def main(argv=None):
    parser = argparse.ArgumentParser(description="TRAE 每日签到（读 CPA 落盘凭据）")
    parser.add_argument("action", nargs="?", default="auto",
                        choices=["auto", "silent", "status", "claim", "all"],
                        help="auto 每日签到 / silent 静默写日志 / status 查状态 / claim 领取 / all 都做")
    parser.add_argument("--dir", default=None, help="CPA 凭据目录（默认探测）")
    args = parser.parse_args(argv)

    files = find_auth_files(args.dir)
    if not files:
        looked = [os.path.join(b, AUTH_GLOB) for b in _cli_proxy_dirs()]
        out = {"result": "NO_AUTH",
               "report": "未找到 CPA 的 trae 凭据。请先在 CPA 面板登录 TRAE；"
                         "或指定 --dir 指向 trae-*.json 所在目录。",
               "looked_in": looked}
        text = json.dumps(out, ensure_ascii=False)
        if args.action == "silent":
            _append_log(text)
        else:
            print(text)
        return 2

    if args.action == "silent":
        codes = []
        for f in files:
            line = run_one(f, "auto")
            _append_log(line)
            codes.append(0)
        return max(codes) if codes else 0

    for f in files:
        print(run_one(f, args.action))
    return 0


def _append_log(line):
    log_path = os.environ.get("TRAE_SIGNIN_LOG")
    if not log_path:
        log_path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "signin.log")
    ts = datetime.now().strftime("%Y-%m-%d %H:%M:%S")
    with open(log_path, "a", encoding="utf-8") as lf:
        lf.write("[%s] %s\n" % (ts, line))


if __name__ == "__main__":
    sys.exit(main())