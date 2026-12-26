
import json, os
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import urlparse, parse_qs

# tags 是 qBittorrent 的原始形态：逗号分隔字符串，没有标签就是空串。
# 这里刻意覆盖三种情况：3 个标签 / 1 个标签 / 0 个标签，
# 外加一个「无分类 + 无标签」的种子，用来验证「（未分类）」与「（无标签）」两个特殊项。
TORRENTS = [
  {"hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","name":"电影A.2024.1080p","state":"stalledUP","progress":1.0,"size":1073741824,"save_path":"/vol2/1000/qbit/电影","category":"电影","tags":"PT, 保种, 4K","content_path":"/vol2/1000/qbit/电影/电影A.2024.1080p/a.mp4"},
  {"hash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","name":"僵尸大包.2023","state":"stalledUP","progress":1.0,"size":5368709120,"save_path":"/vol2/1000/qbit/电影","category":"电影","tags":"PT","content_path":"/vol2/1000/qbit/电影/僵尸大包.2023/b.mp4"},
  # 已下完的整季包，但少了一集：progress=1 且部分文件缺失 => severity=partial（B-001 的主要场景）
  {"hash":"cccccccccccccccccccccccccccccccccccccccc","name":"缺一集.2025.S01","state":"stalledUP","progress":1.0,"size":2147483648,"save_path":"/vol2/1000/qbit/电视剧","category":"电视剧","tags":"","content_path":"/vol2/1000/qbit/电视剧/缺一集.2025.S01"},
  {"hash":"dddddddddddddddddddddddddddddddddddddddd","name":"正常剧.E01","state":"stalledUP","progress":1.0,"size":734003200,"save_path":"/vol2/1000/qbit/电视剧","category":"电视剧","tags":"保种","content_path":"/vol2/1000/qbit/电视剧/正常剧.E01/x.mp4"},
  # 无分类 + 无标签：验证「（未分类）」「（无标签）」筛选（老 qbit 4.x 不返回 tags 字段时也是空标签）
  {"hash":"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee","name":"散装种子.2026","state":"stalledUP","progress":1.0,"size":104857600,"save_path":"/vol2/1000/qbit/其他","category":"","tags":"","content_path":"/vol2/1000/qbit/其他/散装种子.2026/e.mp4"},
]
# priority: 0 = 不下载，1 = 普通（与真实 qBittorrent 的 /torrents/files 字段一致）。
# cccc3333 的第 3 个文件预置 priority=0：验证巡检的 disabledCount 与「补齐会把优先级恢复成 1」。
FILES = {
 "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa":[{"name":"电影A.2024.1080p/a.mp4","size":1073741824,"progress":1.0,"priority":1}],
 "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb":[{"name":"僵尸大包.2023/b.mp4","size":5368709120,"progress":1.0,"priority":1}],
 "cccccccccccccccccccccccccccccccccccccccc":[{"name":"缺一集.2025.S01/e1.mkv","size":734003200,"progress":1.0,"priority":1},
             {"name":"缺一集.2025.S01/e2.mkv","size":734003200,"progress":1.0,"priority":1},
             {"name":"缺一集.2025.S01/e3.mkv","size":679477248,"progress":1.0,"priority":0}],
 "dddddddddddddddddddddddddddddddddddddddd":[{"name":"正常剧.E01/x.mp4","size":734003200,"progress":1.0,"priority":1}],
 "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee":[{"name":"散装种子.2026/e.mp4","size":104857600,"progress":1.0,"priority":1}],
}
# 可选：模拟「账号密码登录」模式（MOCK_AUTH=1）。
# 开启后除 /auth/login 外的接口都要求带 SID Cookie，用来验证客户端的登录/重登逻辑。
AUTH_MODE = os.environ.get('MOCK_AUTH', '') == '1'
MOCK_USER = os.environ.get('MOCK_USER', 'admin')
MOCK_PASS = os.environ.get('MOCK_PASS', 'secret')
MOCK_VERSION = os.environ.get('MOCK_VERSION', 'v5.3.1')  # 真实 qbit 的 /app/version 是纯文本
VALID_SID = set()   # 已登录的 SID 集合；清空即模拟会话过期
LOGIN_CALLS = 0

CALLS=[]     # 所有写接口调用记录 [(path, body)]，用于本地验证是否真的发出去了（含顺序）
RECHECKS=[]  # 重新校验记录：[[hash, ...], ...]
PRIOS=[]     # 文件优先级修改记录：[{"hash":..,"ids":[..],"priority":..}]，验证补齐有没有先恢复优先级
STARTS=[]    # 开始下载记录：[[hash, ...], ...]，验证补齐有没有真的 start

class H(BaseHTTPRequestHandler):
    def log_message(self,*a): pass
    def _json(self, obj):
        b=json.dumps(obj).encode(); self.send_response(200); self.send_header('Content-Type','application/json'); self.send_header('Content-Length',str(len(b))); self.end_headers(); self.wfile.write(b)
    def _authed(self):
        if not AUTH_MODE:
            return True
        raw = self.headers.get('Cookie') or ''
        for part in raw.split(';'):
            k, _, v = part.strip().partition('=')
            if k == 'SID' and v in VALID_SID:
                return True
        return False

    def _deny(self):
        b = b'Forbidden'
        self.send_response(403); self.send_header('Content-Length', str(len(b))); self.end_headers(); self.wfile.write(b)

    def do_GET(self):
        u=urlparse(self.path)
        if u.path == '/__reset':      # 清空已登录会话，模拟 SID 过期
            VALID_SID.clear()
            return self._json({"ok": 1, "valid": 0, "logins": LOGIN_CALLS})
        # 调试用：查看本进程收到的写接口调用（验证 recheck 的 hashes 与「不自动 resume」）
        if u.path == '/__calls':
            return self._json({"calls":[{"path":p,"body":b} for p,b in CALLS],
                               "rechecks":RECHECKS,"prios":PRIOS,"starts":STARTS})
        if not self._authed():
            return self._deny()
        if u.path.endswith('/torrents/info'): return self._json(TORRENTS)
        if u.path.endswith('/torrents/files'):
            h=parse_qs(u.query).get('hash',[''])[0]; return self._json(FILES.get(h,[]))
        # 导出 .torrent：虚构字节，按 hash 区分内容；未知 hash 404（与真实 qBittorrent 一致）
        if u.path.endswith('/torrents/export'):
            h=parse_qs(u.query).get('hash',[''])[0]
            if h not in {t['hash'] for t in TORRENTS}:
                self.send_response(404); self.end_headers(); return
            b = ('d4:infod6:lengthi1e4:name' + str(len(h)) + ':' + h + 'ee').encode()
            self.send_response(200); self.send_header('Content-Type','application/x-bittorrent')
            self.send_header('Content-Length',str(len(b))); self.end_headers(); self.wfile.write(b)
            return
        # 与真实 qBittorrent 一致：纯文本 HTTP 200，例如 v5.3.1（需要登录，走上面的 _authed 检查）
        if u.path.endswith('/app/version'):
            b = MOCK_VERSION.encode()
            self.send_response(200); self.send_header('Content-Type','text/plain')
            self.send_header('Content-Length',str(len(b))); self.end_headers(); self.wfile.write(b)
            return
        self.send_response(404); self.end_headers()
    def do_POST(self):
        n=int(self.headers.get('Content-Length') or 0); body=self.rfile.read(n).decode()
        u=urlparse(self.path)
        if u.path.endswith('/auth/login'):
            global LOGIN_CALLS
            LOGIN_CALLS += 1
            form = parse_qs(body)
            u_ok = form.get('username', [''])[0] == MOCK_USER
            p_ok = form.get('password', [''])[0] == MOCK_PASS
            if u_ok and p_ok:
                sid = 'sid%d' % LOGIN_CALLS
                VALID_SID.add(sid)
                if os.environ.get('MOCK_LOGIN_204', '') == '1':
                    # 模拟 qBittorrent 5.x：登录成功返回 204 + Set-Cookie，无 body
                    self.send_response(204)
                    self.send_header('Set-Cookie', 'SID=%s; path=/' % sid)
                    self.end_headers()
                    return
                b = b'Ok.'
                self.send_response(200)
                self.send_header('Content-Type', 'text/plain')
                self.send_header('Set-Cookie', 'SID=%s; path=/' % sid)
                self.send_header('Content-Length', str(len(b)))
                self.end_headers(); self.wfile.write(b)
            else:
                b = b'Fails.'
                self.send_response(200); self.send_header('Content-Type', 'text/plain')
                self.send_header('Content-Length', str(len(b))); self.end_headers(); self.wfile.write(b)
            return
        if not self._authed():
            return self._deny()
        CALLS.append((u.path, body)); print('POST', u.path, body, flush=True)
        form=parse_qs(body)
        if u.path.endswith('/torrents/filePrio'):
            # 与真实 qBittorrent 一致：ids 是文件在列表里的下标，用 | 分隔
            h = form.get('hash',[''])[0]
            ids = [int(x) for x in form.get('ids',[''])[0].split('|') if x.strip()!='']
            try:
                pri = int(form.get('priority',['0'])[0])
            except ValueError:
                pri = 0
            for i in ids:
                if h in FILES and 0 <= i < len(FILES[h]):
                    FILES[h][i]['priority'] = pri
            PRIOS.append({"hash":h,"ids":ids,"priority":pri})
        elif u.path.endswith('/torrents/recheck'):
            # 只切状态、不自动开始下载：真实 qbit 也是校验完回到原状态
            hashes=[h for h in form.get('hashes',[''])[0].split('|') if h]
            RECHECKS.append(hashes)
            for t in TORRENTS:
                if t['hash'] in hashes: t['state']='checkingUP'
        elif u.path.endswith('/torrents/start'):
            hashes=[h for h in form.get('hashes',[''])[0].split('|') if h]
            STARTS.append(hashes)
            for t in TORRENTS:
                if t['hash'] in hashes and t['state'].startswith('paused'): t['state']='stalledDL'
        self.send_response(200); self.send_header('Content-Length','0'); self.end_headers()

MOCK_PORT = int(os.environ.get('MOCK_PORT', '18999'))  # 需要同时跑多个 mock 场景时改这个
HTTPServer(('127.0.0.1', MOCK_PORT), H).serve_forever()
