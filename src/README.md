# webssh

单文件 WebSSH 面板：浏览器里开终端、传文件、看机器负载。Go 写死编译，前端全部 embed，零外部依赖，一个二进制 + 一个数据目录就能跑。

## 装

```bash
curl -fsSL https://raw.githubusercontent.com/kof99zip/webssh/main/install.sh | sudo bash
```

装完默认只监听 `127.0.0.1:10000`，用 SSH 隧道进：

```bash
ssh -N -L 10000:127.0.0.1:10000 user@你的服务器
# 本地浏览器 http://127.0.0.1:10000  默认 admin / admin
```

install.sh 认这些环境变量：

- `WEBSSH_PORT` 端口，默认 `10000`
- `WEBSSH_BIND` 监听地址，默认 `127.0.0.1`（写 `0.0.0.0` 才是公网，自己加防火墙）
- `WEBSSH_DATA` 数据目录，默认 `/var/lib/webssh`
- `WEBSSH_WEB_DIR` 前端目录直读：设置后 UI 文件从磁盘加载，改 `web/` 里的 JS/CSS 刷新浏览器即生效，不用重编译不用重启（留空 = 用编译时打包的前端）
- `WEBSSH_VERSION` 指定版本，默认取最新 release
- `WEBSSH_REPO` 仓库，默认 `kof99zip/webssh`
- `PREFIX` 二进制落点，默认 `/usr/local/bin`
- `WEBSSH_LOCAL_DIR` 离线装机：指向本地源码目录，直接用本地 Go 编译，不联网
- `WEBSSH_UNIT_DIR` / `WEBSSH_ENV_FILE` / `WEBSSH_SKIP_SYSTEMCTL` 测试用覆盖，正常不用管

离线/内网：

```bash
git clone https://github.com/kof99zip/webssh && cd webssh
sudo WEBSSH_LOCAL_DIR=$PWD bash install.sh
```

## 手动跑

```bash
go build -o webssh .
./webssh -bind 127.0.0.1 -port 10000 -data ./data
```

参数也可以走环境变量：`WEBSSH_BIND` / `WEBSSH_PORT` / `WEBSSH_DATA` / `WEBSSH_ADDR`（`host:port` 整体覆盖）。
`-strict-hostkey=false` 关掉「主机密钥变了就拒连」（默认开，开着更安全）。

## 数据目录里有什么

```
master.key        AES 主密钥，加密所有存的 SSH 密码/私钥。丢了这个，存的凭据全部解不开
auth.json         admin 账号（bcrypt 哈希）和会话密钥
store.json        主机列表 + 私钥 + 分组（密码/私钥字段 master.key 加密后落盘）
known_hosts.json  记住的主机公钥指纹
```

`master.key` 第一次启动自动生成（32 字节随机，0600）。**备份它**，跟 hosts/keys 一起搬机器才不丢密码。

## 改账号

面板左下角「账号」按钮，登录后点开就是。用户名和新密码一起改，也可以只改其中一项：

- 用户名：2–32 位，字母/数字开头，只能含字母、数字、`_` `.` `-`
- 新密码：至少 6 位，留空表示不改
- 原密码必填，改完会轮换会话密钥，其它设备上的登录全部失效，当前这个自动续签

等效 API：`POST /api/account {old, user, new}`，返回 `{ok, user}`。
只改密码也可以用老接口 `POST /api/password {old, new}`。

没有面板也能直接改文件（服务停掉再动）：

```bash
sudo systemctl stop webssh
sudo python3 - <<'PY'
import json
p = "/var/lib/webssh/auth.json"
d = json.load(open(p))
d["username"] = "ops"
json.dump(d, open(p, "w"), indent=2)
PY
sudo chmod 600 /var/lib/webssh/auth.json
sudo systemctl start webssh
```

密码哈希不动，所以登录名改了密码还是原来那个。

## 能干什么

- 终端：xterm.js + WebSocket，多标签、断线重连、窗口自适应、改字号
- 文件：列表 / 进目录 / 上传（可整文件夹，保留子目录结构）/ 下载 / 重命名 / 删除 / 新建目录 / 在线编辑 / 改权限（octal + 递归，符号链接不跟进）
- 主机：增删改查、连通性测试、密码或私钥登录、记住主机指纹
- 密钥：生成 ed25519 / 上传已有私钥 / 导出公钥
- 监控：CPU、内存、磁盘、负载、进程，走 SFTP/proc 不额外装 agent

## 安全边界

- 面板密码 bcrypt 存，登录后发 HttpOnly 会话 cookie
- SSH 密码和私钥用 master.key AES-GCM 加密落盘，明文不落盘
- 主机指纹首次连接记录，之后变了默认拒连（抗中间人）
- 默认绑回环，公网部署自己套 nginx + TLS + 强密码，别裸奔 10000

## 改端口

```bash
sudo sed -i 's/^WEBSSH_PORT=.*/WEBSSH_PORT=9000/' /etc/default/webssh
sudo systemctl restart webssh
# 隧道那头 -L 的端口也跟着改
```

## 卸载

```bash
sudo systemctl disable --now webssh
sudo rm /etc/systemd/system/webssh.service /etc/default/webssh /usr/local/bin/webssh
sudo rm -rf /var/lib/webssh   # 数据目录，master.key 在里面，删了就没了
```

## 构建

```bash
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o webssh .
```

交叉编译：

```bash
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o webssh-linux-arm64 .
```

版本号来自 `VERSION` 文件，编译时 embed 进去，启动日志会打出来。

## HTTP API

全部 JSON，除 `/api/login` 外都要会话 cookie（否则 401）。

```
POST /api/login              {user,password} -> {ok,user}
POST /api/logout             -
GET  /api/me                 -> {user}
POST /api/password           {old,new}                     只改密码
POST /api/account            {old,user,new}                改用户名/密码，new 留空不改密码
GET  /api/bootstrap          前端首屏：主机/密钥/分组/版本一把给

GET  /api/hosts              -> [Host]
POST /api/hosts              存主机（无 id 即新增，返回落盘后的 Host）
GET  /api/hosts/delete?id=
POST /api/hosts/test         {id} 或完整 Host，测连通性
GET  /api/keys               -> [SSHKey]
POST /api/keys               {id,name,private,comment} 存已有私钥
POST /api/keys/generate      {name,type,bits} -> {id,public,private}
GET  /api/keys/delete?id=
GET  /api/keys/public?id=

GET  /api/files?host=&path=          列目录 -> {entries:[{name,isDir,size,mode,modTime}]}
GET  /api/files/stat?host=&path=
POST /api/files/mkdir                 {host,path}
POST /api/files/rename                {host,path,to}
POST /api/files/delete                {host,path}
POST /api/files/chmod                 {host,path,mode,recursive}  符号链接直接拒，递归跳过链接
GET  /api/files/read?host=&path=     -> {content}
POST /api/files/write                 {host,path,content}
GET  /api/files/download?host=&path=  原始字节流
POST /api/files/upload?host=&path=&rel=[..]&mode=  multipart，rel 保留子目录

GET  /api/stats?host=                快照：CPU/内存/磁盘/负载
GET  /api/stats/runtime?host=        持续采样
GET  /api/sessions                   -> 活动终端会话
POST /api/sessions/close             {id}
GET  /ws?host=&cols=&rows=           WebSocket，二进制帧即终端字节流
```

`mode` 是八进制字符串，1–4 位，范围 `0`–`7777`（比如 `644` / `755` / `4755`）；非法值直接 400。`recursive=true` 且目标是目录时递归改整棵树，符号链接不跟进。
