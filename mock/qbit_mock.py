
import json, os
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import urlparse, parse_qs

TORRENTS = [
  {"hash":"aaaa1111","name":"电影A.2024.1080p","state":"stalledUP","progress":1.0,"size":1073741824,"save_path":"/vol2/1000/qbit/电影","category":"电影","content_path":"/vol2/1000/qbit/电影/电影A.2024.1080p/a.mp4"},
  {"hash":"bbbb2222","name":"僵尸大包.2023","state":"stalledUP","progress":1.0,"size":5368709120,"save_path":"/vol2/1000/qbit/电影","category":"电影","content_path":"/vol2/1000/qbit/电影/僵尸大包.2023/b.mp4"},
  # 已下完的整季包，但少了一集：progress=1 且部分文件缺失 => severity=partial（B-001 的主要场景）
  {"hash":"cccc3333","name":"缺一集.2025.S01","state":"stalledUP","progress":1.0,"size":2147483648,"save_path":"/vol2/1000/qbit/电视剧","category":"电视剧","content_path":"/vol2/1000/qbit/电视剧/缺一集.2025.S01"},
  {"hash":"dddd4444","name":"正常剧.E01","state":"stalledUP","progress":1.0,"size":734003200,"save_path":"/vol2/1000/qbit/电视剧","category":"电视剧","content_path":"/vol2/1000/qbit/电视剧/正常剧.E01/x.mp4"},
]
FILES = {
 "aaaa1111":[{"name":"电影A.2024.1080p/a.mp4","size":1073741824,"progress":1.0}],
 "bbbb2222":[{"name":"僵尸大包.2023/b.mp4","size":5368709120,"progress":1.0}],
 "cccc3333":[{"name":"缺一集.2025.S01/e1.mkv","size":734003200,"progress":1.0},
             {"name":"缺一集.2025.S01/e2.mkv","size":734003200,"progress":1.0},
             {"name":"缺一集.2025.S01/e3.mkv","size":679477248,"progress":1.0}],
 "dddd4444":[{"name":"正常剧.E01/x.mp4","size":734003200,"progress":1.0}],
}
CALLS=[]     # 所有写接口调用记录 [(path, body)]，用于本地验证是否真的发出去了
RECHECKS=[]  # 重新校验记录：[[hash, ...], ...]

class H(BaseHTTPRequestHandler):
    def log_message(self,*a): pass
    def _json(self, obj):
        b=json.dumps(obj).encode(); self.send_response(200); self.send_header('Content-Type','application/json'); self.send_header('Content-Length',str(len(b))); self.end_headers(); self.wfile.write(b)
    def do_GET(self):
        u=urlparse(self.path)
        # 调试用：查看本进程收到的写接口调用（验证 recheck 的 hashes 与「不自动 resume」）
        if u.path == '/__calls':
            return self._json({"calls":[{"path":p,"body":b} for p,b in CALLS],"rechecks":RECHECKS})
        if u.path.endswith('/torrents/info'): return self._json(TORRENTS)
        if u.path.endswith('/torrents/files'):
            h=parse_qs(u.query).get('hash',[''])[0]; return self._json(FILES.get(h,[]))
        if u.path.endswith('/app/version'): return self._json({"version":"mock"})
        self.send_response(404); self.end_headers()
    def do_POST(self):
        n=int(self.headers.get('Content-Length') or 0); body=self.rfile.read(n).decode()
        u=urlparse(self.path)
        CALLS.append((u.path, body)); print('POST', u.path, body, flush=True)
        form=parse_qs(body)
        if u.path.endswith('/torrents/recheck'):
            # 只切状态、不自动开始下载：真实 qbit 也是校验完回到原状态
            hashes=[h for h in form.get('hashes',[''])[0].split('|') if h]
            RECHECKS.append(hashes)
            for t in TORRENTS:
                if t['hash'] in hashes: t['state']='checkingUP'
        self.send_response(200); self.send_header('Content-Length','0'); self.end_headers()

HTTPServer(('127.0.0.1', 18999), H).serve_forever()
