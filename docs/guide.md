# 사용 설명서

> cloudinfra를 **쓰는 사람**을 위한 문서입니다. 가입해서 첫 요청을 보내기까지의 순서, 예제, 한도, 오류가 났을 때 할 일을 적습니다.
> 요청과 응답의 정확한 형식은 이 문서의 9절에, 서비스를 띄우는 방법은 [implementation.md](implementation.md) 5절에 있습니다.
> 같은 내용이 웹 화면의 "시작하기"에도 있습니다. 거기에는 주소가 채워져 있습니다.

## 1. 무엇을 쓸 수 있나

| 서비스 | 내용 |
|---|---|
| 데이터베이스 | MariaDB 또는 SQLite 데이터베이스. 만들 때 고른다 (고르지 않으면 서버의 기본 엔진이고, 보통 MariaDB다). SQL을 HTTP로 보내 쓰고, MariaDB는 쓰던 드라이버나 도구로 바로 붙을 수도 있다 (3절) |
| 파일 저장소 | 버킷(통)에 파일을 올리고 받는다. 파일은 모든 장비에 복제된다 |

서비스는 장비 여러 대로 돌게 만들었습니다 (2대면 이중화, 3대 이상이면 다중화). 한 대가 꺼져도 이어지지만, 넘어가는 몇 초 동안은 `503`이 올 수 있습니다 (5절). 시험 운영인 지금은 한 대로 돌 수 있고, 그때는 그 장비가 꺼지면 서비스도 멈춥니다.

## 2. 시작하기

1. 운영자에게 **서비스 주소**와 **초대 코드**를 받습니다.
2. 서비스 주소를 브라우저로 열고 "가입"에서 아이디, 비밀번호(8자 이상), 초대 코드를 넣습니다.
3. 화면이 **API 키**를 보여 줍니다. `ci_`로 시작합니다. **지금만 볼 수 있으니** 안전한 곳에 적어 둡니다.
4. 프로그램에서는 모든 요청에 이 헤더를 붙입니다: `Authorization: Bearer <키>`

화면 없이 가입하려면:

```bash
export B=<서비스 주소>/v1
curl -X POST $B/accounts -H 'Content-Type: application/json' \
  -d '{"name":"<아이디>","password":"<비밀번호>","invite":"<초대 코드>"}'
```

아래 예제는 `B`(주소)와 `KEY`(API 키)를 정해 둔 것으로 봅니다.

```bash
export KEY=<API 키>
```

## 3. 데이터베이스 예제

만들면 `id`가 나옵니다. 그 `id`로 SQL을 보냅니다.

```bash
curl -X POST $B/databases -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' -d '{"name":"shop"}'
export DB=<id>

curl -X POST $B/databases/$DB/query -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"sql":"CREATE TABLE item (id INTEGER PRIMARY KEY, name TEXT, price INTEGER)"}'

curl -X POST $B/databases/$DB/query -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"sql":"INSERT INTO item (name, price) VALUES (?, ?)","params":["연필",500]}'

curl -X POST $B/databases/$DB/query -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' -d '{"sql":"SELECT * FROM item"}'
```

마지막 요청의 응답:

```json
{ "columns": ["id", "name", "price"], "rows": [[1, "연필", 500]], "truncated": false }
```

- **값은 SQL에 직접 넣지 말고 `params`로 보냅니다.** 사용자가 입력한 글자를 SQL에 이어 붙이면 SQL 주입 공격을 당합니다.
- 한 요청에 문장 하나만 실행됩니다. 여러 문장을 "전부 되거나 전부 안 되게" 하려면 `batch`를 씁니다 (100문장까지).

```bash
curl -X POST $B/databases/$DB/batch -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"statements":[{"sql":"UPDATE item SET price = price - 100 WHERE id = 1"},
                     {"sql":"INSERT INTO item (name, price) VALUES (?, ?)","params":["지우개",300]}]}'
```

### Python

표준 라이브러리만 씁니다. `503`과 `429`에서 기다렸다 다시 보내는 부분까지 넣었습니다.

```python
import json, time, urllib.request, urllib.error

B, KEY, DB = "<서비스 주소>/v1", "<API 키>", "<id>"

def query(sql, params=(), tries=5):
    req = urllib.request.Request(f"{B}/databases/{DB}/query", method="POST",
        data=json.dumps({"sql": sql, "params": list(params)}).encode(),
        headers={"Authorization": f"Bearer {KEY}", "Content-Type": "application/json"})
    for _ in range(tries):
        try:
            with urllib.request.urlopen(req) as res:
                return json.load(res)
        except urllib.error.HTTPError as e:
            body = json.load(e)
            # not_replicated는 쓰기가 이미 기록됐을 수 있어 그대로 다시 보내지 않는다 (5절)
            if e.code not in (429, 503) or body["error"]["code"] == "not_replicated":
                raise RuntimeError(body["error"]["message"])
            time.sleep(int(e.headers.get("Retry-After", "2")))
    raise RuntimeError("서비스가 응답하지 않습니다.")

print(query("SELECT name, price FROM item WHERE price < ?", [1000])["rows"])
```

### JavaScript (Node.js 18 이상)

```javascript
const B = "<서비스 주소>/v1", KEY = "<API 키>", DB = "<id>";

async function query(sql, params = []) {
  const res = await fetch(`${B}/databases/${DB}/query`, {
    method: "POST",
    headers: { Authorization: `Bearer ${KEY}`, "Content-Type": "application/json" },
    body: JSON.stringify({ sql, params }),
  });
  const body = await res.json();
  if (!res.ok) throw new Error(body.error.message);
  return body;
}

console.log((await query("SELECT count(*) FROM item")).rows);
```

API 키는 **서버에서 도는 프로그램에만** 넣습니다. 웹 페이지나 앱에 넣어 배포하면 누구나 꺼내 볼 수 있고, 키를 가진 쪽은 계정의 모든 데이터를 읽고 지울 수 있습니다.

### MySQL·MariaDB 드라이버로 직접 붙기

MariaDB 엔진의 데이터베이스는 HTTP 대신 MySQL·MariaDB 드라이버나 DBeaver 같은 도구로 바로 붙을 수 있습니다. 서버가 직접 접속을 켜 두었을 때만 됩니다. 붙을 때 쓰는 계정의 이름과 비밀번호는 직접 정합니다. 데이터베이스를 만들 때 함께 정하거나, 만든 뒤 웹 화면의 데이터베이스 화면("직접 접속")이나 API로 정합니다.

```bash
curl -X PUT $B/databases/$DB/connection -H "Authorization: Bearer $KEY" \
  -H "Content-Type: application/json" -d '{"user":"shop_app","password":"<정한 비밀번호>"}'
```

계정 이름은 이 서버 전체에서 하나여야 해서, 다른 사람이 쓰고 있는 이름은 거절됩니다. 주소와 포트는 아래로 받습니다.

```bash
curl $B/databases/$DB/connection -H "Authorization: Bearer $KEY"
```

```text
{ "host": "<주소>", "port": <포트>, "user": "shop_app", "database": "t_<id>" }
```

받은 값과 정한 비밀번호로 `mysql://<user>:<password>@<host>:<port>/<database>` 주소를 만들어 드라이버에 넣습니다. 어느 장비의 주소로 붙어도 쓰기를 받는 장비로 이어지고, 그 장비가 바뀌면 연결이 한 번 끊깁니다. 커넥션 풀을 쓰면 다시 붙습니다.

비밀번호는 서버가 원문을 갖고 있지 않아 다시 볼 수 없습니다. 잊었거나 샜으면 같은 요청으로 새로 정합니다 (`user`를 빼면 이름은 그대로입니다). 붙어 있던 연결은 끊깁니다. 계정을 없애려면 `DELETE /databases/{id}/connection`입니다.

접속 정보의 `tls`가 `true`인 서버는 암호화한 접속만 받습니다. 도구에서 SSL/TLS를 켜고 붙습니다 (DBeaver: 드라이버 속성의 `useSSL`이나 SSL 탭, `mariadb` 명령: `--ssl`, 주소 형식: `?tls=true` 또는 `?ssl-mode=REQUIRED` 등 드라이버마다 다릅니다). 켜지 않으면 비밀번호가 맞아도 `Access denied`가 납니다.

접속 정보의 `ca`가 `true`면 서버의 인증서를 이 서버의 자체 인증 기관이 서명한 것입니다. 인증 기관의 인증서를 내려받아 도구에 넣어야 붙는 서버가 진짜인지 확인됩니다 (화면의 "직접 접속" 칸에도 내려받는 링크가 있습니다).

```bash
curl -o cloudinfra-ca.pem $B/tls/ca
mariadb -h <주소> -P <포트> -u <계정> -p --ssl-ca=cloudinfra-ca.pem --ssl-verify-server-cert <데이터베이스>
```

DBeaver는 연결 설정의 SSL 탭에서 "Use SSL"을 켜고 "CA certificate"에 이 파일을 고릅니다. 인증서를 넣지 않고 "서버 인증서 확인 안 함"으로도 붙을 수는 있지만, 그러면 암호화만 되고 중간에서 가로채는 서버를 가려내지 못합니다. 이 파일은 믿을 수 있는 경로로 한 번만 받으면 되고, 서버의 주소가 바뀌어도 그대로 씁니다.

## 4. 파일 저장소 예제

```bash
curl -X PUT $B/buckets/photos -H "Authorization: Bearer $KEY"

curl -X PUT $B/buckets/photos/objects/2026/cat.jpg -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: image/jpeg' --data-binary @cat.jpg

curl $B/buckets/photos/objects/2026/cat.jpg -H "Authorization: Bearer $KEY" -o cat.jpg

curl "$B/buckets/photos/objects?prefix=2026/" -H "Authorization: Bearer $KEY"
```

- 파일 이름에 `/`를 써서 폴더처럼 나눌 수 있고, `prefix`로 그 아래만 볼 수 있습니다.
- 같은 이름으로 올리면 덮어씁니다. 이전 내용은 남지 않습니다.
- 파일은 키가 있어야만 받을 수 있습니다. 누구에게나 열리는 링크는 없습니다.

## 5. 오류가 났을 때

오류는 `{"error": {"code": "...", "message": "..."}}` 모양으로 옵니다. 프로그램에서는 `code`로 구분합니다.

| 상태와 코드 | 뜻 | 할 일 |
|---|---|---|
| `401 unauthorized` | 키가 없거나 폐기됐다 | 키를 확인한다. 잃어버린 키는 다시 볼 수 없으니 새로 발급한다 |
| `403 account_suspended` | 운영자가 계정을 정지했다 | 운영자에게 문의한다. 데이터는 지워지지 않았다 |
| `404 not_found` | 없거나 내 것이 아니다 | `id`와 이름을 확인한다 |
| `408 query_timeout` | 질의가 5초 안에 끝나지 않았다. 쓰던 내용은 되돌려졌다 | 색인을 만들거나 질의를 나눈다 |
| `429 rate_limited` | 분당 요청 한도를 넘었다 | `Retry-After` 헤더의 초만큼 기다렸다 다시 보낸다 |
| `503 node_unavailable`, `503 cluster_unavailable` | 장비가 꺼졌거나 다른 장비로 넘어가는 중이다 | `Retry-After`만큼 기다렸다 다시 보낸다. 보통 10초 안에 풀린다 |
| `503 not_replicated` | 다른 장비에 복제하지 못했다. **쓰기는 이미 기록됐을 수 있다** | 다시 보내기 전에 `SELECT`로 확인한다. 또는 두 번 실행돼도 결과가 같은 문장으로 쓴다 (MariaDB는 `INSERT IGNORE`, SQLite는 `INSERT OR IGNORE`, 고유 키) |
| `400 sql_error`, `403 sql_not_allowed` | SQL이 틀렸거나 막혀 있다 | 6절을 본다 |
| `403` (본문이 `forbidden`) | 운영자가 이 주소를 막았다 | 운영자에게 문의한다 |
| 직접 접속이 붙자마자 끊긴다 | 비밀번호를 여러 번 틀려 주소가 한동안 막혔거나 (10분에 10번이면 1시간), 한 주소에서 연결을 너무 많이 열었다 | 기다렸다 다시 붙는다. 급하면 운영자에게 풀어 달라고 한다 |

**프로그램에는 `503`과 `429`에서 기다렸다 다시 보내는 코드를 꼭 넣습니다.** 장비가 폰이라 한 대가 꺼지는 일을 정상으로 보고 만든 서비스입니다.

## 6. 한도와 제약

아래는 기본 한도이고 아직 임시 값입니다. 운영자가 계정마다 다르게 정할 수 있습니다. 지금 쓰는 양은 웹 화면의 "개요"나 `GET /usage`로 봅니다.

| 항목 | 한도 |
|---|---|
| 데이터베이스 | 계정마다 3개, 하나에 100MB |
| 파일 저장소 | 계정마다 1GB, 버킷 10개, 파일 하나에 50MB |
| 요청 | 분당 120회 |
| 질의 | 5초, 결과 1,000행 또는 4MB까지 (넘으면 잘리고 `truncated: true`) |
| 묶음(`batch`) | 100문장 |
| API 키 | 계정마다 10개 |

- 엔진은 데이터베이스를 만들 때 고릅니다. 만든 뒤에는 바꿀 수 없습니다.

| | MariaDB | SQLite |
|---|---|---|
| 맞는 경우 | MySQL·MariaDB용으로 만든 앱, 익숙한 문법과 자료형 | 작은 앱 |
| SQL | MariaDB 문법 (`AUTO_INCREMENT`, `NOW()`, `DATETIME`, `DECIMAL`) | SQLite 문법 |
| 다른 장비로 복제 | 됩니다. 쓰기는 다른 장비 한 곳 이상이 받은 뒤에 "됨"으로 답합니다 | 됩니다. 쓰기는 복제된 뒤에 "됨"으로 답합니다 |
| 장비 한 대가 꺼지면 | 다른 장비가 이어받습니다 (몇 초) | 다른 장비가 이어받습니다 |
| 표 구조 변경을 `batch`로 묶기 | 되돌려지지 않습니다 | 함께 되돌려집니다 |
| 용량 한도에 닿으면 | 읽기, `DELETE`, `DROP TABLE`만 됩니다. 지우면 풀립니다 | 쓰기가 거절됩니다 |

- MariaDB에서는 `DECIMAL`, 날짜, 시각이 글로 옵니다 (자릿수를 잃지 않기 위해서입니다).
- MariaDB에 드라이버로 직접 붙은 연결은 한 문장이 30초 안에 끝나야 하고, 데이터베이스마다 연결을 8개까지 열 수 있습니다. 다른 장비에 복제하지 못한 쓰기는 10초 뒤에 연결이 끊깁니다 (그 쓰기는 성공으로 보지 않습니다).
- SQLite에서 막혀 있는 SQL: `ATTACH`, `VACUUM`, 대부분의 `PRAGMA`, 임시 테이블, `BEGIN`·`COMMIT` (`batch`로 대신합니다).
- 결과가 1,000행을 넘으면 `WHERE id > ? ORDER BY id LIMIT 1000`처럼 나눠 읽습니다.
- 사용량의 "하루"는 UTC 기준입니다 (한국 시간 오전 9시에 날짜가 바뀝니다).

## 7. 키와 비밀번호 관리

- 프로그램마다 키를 따로 발급하고 용도를 적어 둡니다 (웹 화면의 "API 키"). 하나가 새면 그것만 폐기하면 됩니다.
- 새 키는 웹 화면에 로그인해서, 또는 아이디와 비밀번호를 보내서 만듭니다. API 키만으로는 새 키를 만들 수 없습니다.
- 비밀번호는 웹 화면의 "계정"에서 바꿉니다. 바꾸면 모든 로그인이 풀리고, API 키는 그대로 남습니다.
- **비밀번호를 잊으면 스스로 되찾을 수 없습니다.** 이메일을 받지 않기 때문입니다. 운영자에게 알리면 임시 비밀번호로 바꿔 줍니다. 받으면 바로 로그인해서 바꾸세요.
- 웹 화면의 로그인은 탭을 닫거나 12시간이 지나면 풀립니다.

## 8. 알아 둘 것

- 아직 시험 운영입니다. 백업이 자동으로 되지 않으니, 잃으면 안 되는 데이터는 따로 사본을 둡니다.
- 맡긴 데이터베이스를 한 번에 통째로 받아 가는 API는 아직 없습니다. HTTP API로는 `SELECT`로 읽어 가야 합니다. MariaDB 엔진은 직접 접속으로 붙어 쓰던 도구로 덤프를 뜨는 길이 있습니다 (아직 시험하지 않았습니다).
- 직접 접속으로 주고받은 양은 사용량에 잡히지 않습니다.

## 9. API 형식

모든 주소는 `/v1`로 시작하고, 요청과 응답은 JSON이다 (파일 내용은 예외).
가입, 로그인, 키 발급을 뺀 모든 요청에는 `Authorization: Bearer <API 키>` 헤더가 필요하다. 로그인해서 받은 세션도 API 키 자리에 쓸 수 있다.

`/v1`로 시작하지 않는 주소는 웹 화면이다. 고객 화면은 `/login`, `/databases`, `/files`, `/keys`처럼 맨 앞에 있고, 운영자 화면은 `/admin` 아래에 있다 (`/admin/login`, `/admin/status`, `/admin/accounts`). 화면의 파일은 `/assets/…`에 있다.

오류는 이 모양으로 온다. `code`는 바뀌지 않는 값이라 프로그램에서 분기에 쓸 수 있다.

```json
{ "error": { "code": "not_found", "message": "데이터베이스가 없습니다." } }
```

아래 예시는 `B=http://127.0.0.1:7300/v1`, `H="Authorization: Bearer $KEY"`를 정해 둔 것으로 본다.

### 여러 노드

서비스는 노드 여러 대로 이루어진다. 어느 노드로 요청을 보내도 결과는 같다. 계정과 키는 모든 노드가 함께 안다.

- **데이터베이스**는 주 노드가 처리하고, 다른 노드로 온 요청은 주 노드로 넘겨진다. 주 노드는 엔진과 상관없이 한 대다. 목록의 `node`는 그 DB가 지금 있는 노드다.
- 주 노드가 죽으면 다른 노드가 스스로 주 노드가 되어 이어받고, DB 목록의 `node`가 바뀐다. 모든 DB가 함께 넘어간다. 이어받기까지의 몇 초 동안 DB에 대한 요청은 `503 node_unavailable`이 온다. `Retry-After`만큼 기다렸다 다시 보내면 된다. 직접 접속으로 붙어 있던 연결은 끊기므로 다시 붙는다. 파일 저장소는 그대로 된다.
- **파일**은 모든 노드에 있다. 요청을 받은 노드가 직접 처리하고, 어느 한 노드가 꺼져도 올리고 받을 수 있다. 버킷 목록의 `node`는 버킷을 만든 노드일 뿐이다.
- 쓰기나 올리기를 다른 노드가 하나도 받지 못하면 `503 not_replicated`가 온다. DB 쓰기는 이때 주 노드에 이미 기록돼 있을 수 있으므로, 다시 보내기 전에 결과를 확인한다.
- DB 목록에서 `bytes`가 `null`이면 그 DB의 주 노드가 답하지 않아 크기를 모른다는 뜻이다.

| 동작 | 요청 | 비고 |
|---|---|---|
| 살아 있는지 | `GET /health` | 키 없이 부른다. `{ok, node, version}`. `version`은 그 노드의 프로그램 버전이다 |
| 노드 목록 | `GET /nodes` | `{nodes: [{name, alive, leader, self, version}]}`. `self`는 이 요청을 받은 노드다. `version`은 살아 있는 노드만 있다 |

### 계정과 키

| 동작 | 요청 | 비고 |
|---|---|---|
| 가입 | `POST /accounts` `{name, password, invite}` | 첫 API 키를 함께 돌려준다. 키는 이때만 볼 수 있다 |
| 키 추가 발급 | `POST /keys` `{name, password, label}` | 비밀번호로 확인한다. 로그인 세션으로 부를 때는 `{label}`만 보낸다. API 키만으로는 만들 수 없다 (`401 bad_credentials`) |
| 로그인 | `POST /sessions` `{name, password}` | `201 {token, expires_at, name}`. `token`은 12시간 동안 API 키처럼 쓴다. 키 목록에는 나오지 않는다 |
| 로그아웃 | `DELETE /sessions` | 지금 쓴 세션을 끝낸다. API 키로 부르면 아무 일도 하지 않는다. `204` |
| 비밀번호 바꾸기 | `POST /account/password` `{password, new_password}` | `204`. 모든 로그인 세션이 끝난다. API 키는 그대로다 |
| 키 목록 | `GET /keys` | 키 원문은 나오지 않는다 |
| 키 폐기 | `DELETE /keys/{id}` | |
| 내 계정 | `GET /account` | |
| 사용량과 한도 | `GET /usage` | 최근 30일의 요청 수와 전송량 |

```bash
curl -X POST $B/accounts -H 'Content-Type: application/json' \
  -d '{"name":"kim","password":"<8자 이상>","invite":"<초대 코드>"}'
```

### 운영자

운영자 계정이 **로그인 세션으로** 부른다. 고객 계정에는 이 주소들이 `404`로 보인다. `GET /account`의 `admin`으로 자기가 운영자인지 안다.

- 운영자는 웹 화면의 `/admin/login`에서 로그인한다. 운영자 화면은 모두 `/admin` 아래에 있고, 고객 계정에는 없는 주소로 보인다.
- 운영자 계정은 가입으로 만들 수 없다. 서버가 도는 기기에서 `cloudinfra operator <이름>`으로 만든다 (이름은 `ADMIN_NAMES`에 적은 것).
- 운영자의 아이디는 **대소문자를 가린다.** `OpsAdmin`으로 만든 계정은 `opsadmin`으로 로그인할 수 없다 (없는 계정과 똑같이 `401 bad_credentials`). 고객의 아이디는 가리지 않는다.
- 운영자의 이름과 대소문자만 다른 아이디로는 가입할 수 없다 (`409 exists`).
- 운영자 계정은 서비스를 관리하기만 한다. 데이터베이스, 파일 저장소, API 키, 사용량의 주소를 부르면 `403 operator_only`가 온다. 부를 수 있는 것은 `/account`, `/sessions`, `/admin/…`이다.

| 동작 | 요청 | 비고 |
|---|---|---|
| 서비스 상태 | `GET /admin/status` | `{service: {version, node, started_at, now, pair, engines, signup_open}, counts: {accounts, suspended, operators, databases, databases_by_engine, storage_bytes, requests_today, requests_30d}, nodes: [{name, alive, leader, self, version}], mariadb: {used, managed, primary, process_alive, healthy, position, copies}, relay: {on, addr, connections, max, tls}, host: {memory_total_bytes, memory_available_bytes, disk_total_bytes, disk_free_bytes, go_memory_bytes, goroutines}}`. `host`와 `mariadb`의 프로세스·복제 상태는 요청을 받은 노드의 것이다. `copies`와 `position`은 그 노드가 MariaDB의 주 노드일 때만 온다. `healthy`는 주 노드에서는 모든 복제본이 살아 있고 같은 데까지 따라왔는지, 복제본에서는 주 노드를 온전히 따라가고 있는지다. 기기의 메모리는 Linux와 Android에서만 온다 |
| 모든 데이터베이스 | `GET /admin/databases` | `{databases: [{id, name, account, account_id, engine, node, created_at, bytes, limit_bytes, direct_login}], node}`. 모든 고객의 것이다. 안의 내용은 주지 않는다. `bytes`는 요청을 받은 노드가 잰 값이다 |
| 계정 목록 | `GET /admin/accounts` | `{accounts: [{id, name, created_at, suspended, admin, admin_active, databases, keys, storage_bytes, requests_30d, last_active_day, limits, own_limits}]}`. `admin`은 운영자 계정이라는 뜻이고, `admin_active`는 그 이름이 지금 `ADMIN_NAMES`에 있다는 뜻이다. `limits`는 적용되는 값, `own_limits`는 이 계정에만 정한 값(0은 기본값)이다 |
| 정지, 해제 | `POST /admin/accounts/{id}/suspend` `{suspended}` | `204`. 운영자 계정은 정지할 수 없다 (`400 is_admin`) |
| 한도 | `PUT /admin/accounts/{id}/limits` `{databases, database_bytes, storage_bytes, requests_per_minute}` | `204`. 빼거나 0을 주면 기본값이다. 운영자 계정에는 한도가 없다 (`400 is_admin`) |
| 비밀번호 재설정 | `POST /admin/accounts/{id}/password` `{new_password}` | `204`. 그 계정의 세션이 끝난다 |
| 보안 현황 | `GET /admin/security` | `{blocks: [{addr, reason, by, auto, created, until}], events: [{at, kind, ip, detail, count}], node, your_ip, direct}`. `blocks`는 막은 주소(모든 노드가 같이 본다), `events`는 요청을 받은 노드의 최근 기록(최근 것부터, 300줄까지, 다시 띄우면 비워진다). 시각은 유닉스 초다 |
| 주소 막기 | `POST /admin/blocks` `{addr, hours, reason}` | `201`. `addr`은 IP 하나나 대역(CIDR). `hours`를 빼거나 0을 주면 풀 때까지다. 웹 화면, API, 직접 접속을 모두 막는다. 이 기기의 주소, 지금 접속한 주소, 너무 넓은 대역(IPv4 /8 미만)은 `400 bad_address` |
| 주소 풀기 | `DELETE /admin/blocks?addr=` | `204`. 서비스가 스스로 막은 것도 푼다. 막혀 있지 않으면 `404` |

직접 접속(MariaDB 드라이버)에서 10분 안에 로그인을 10번 틀린 주소는 서비스가 1시간 동안 스스로 막는다 (`auto`가 `true`, `by`가 `"auto"`). 이것은 직접 접속만 막고 웹 화면과 API는 그대로 둔다. 한 주소는 직접 접속을 동시에 16개, 1분에 60번까지 열 수 있다. 막힌 주소가 웹 화면이나 API를 부르면 `403`이 온다.

### 데이터베이스

| 동작 | 요청 |
|---|---|
| 만들기 | `POST /databases` `{name, engine, user, password}` (어느 노드로 보내도 주 노드에 만들어진다). `engine`은 `mariadb` 또는 `sqlite`이고, 빼면 기본 엔진이다. `user`와 `password`는 선택이고 MariaDB 엔진에서만 된다: 직접 접속 계정을 함께 만든다. 계정을 만들지 못하면 DB도 만들어지지 않는다 |
| 목록 | `GET /databases` → `{databases: [{id, name, engine, node, created_at, bytes}], engines}`. `engines`는 쓸 수 있는 엔진이고 첫째가 기본이다 |
| 질의 | `POST /databases/{id}/query` `{sql, params}` |
| 여러 문장을 한 번에 | `POST /databases/{id}/batch` `{statements: [{sql, params}, …]}` |
| 지우기 | `DELETE /databases/{id}` |
| 직접 접속 정보 | `GET /databases/{id}/connection` → `{host, port, user, database, tls, ca}`. 계정을 아직 정하지 않았으면 `user`가 빈 문자열이다. `tls`가 `true`면 암호화한 접속만 받는다 (클라이언트에서 TLS를 켠다). 비밀번호는 돌려주지 않는다 (서버에 원문이 없다). MariaDB 엔진의 DB만 되고, 서버가 직접 접속을 켜 두지 않았거나 SQLite DB면 `direct_unavailable` |
| 인증 기관의 인증서 | `GET /tls/ca` → PEM 파일. 로그인 없이 받는다. 접속 정보의 `ca`가 `true`인 서버(자체 인증 기관)에서만 되고, 아니면 404 |
| 직접 접속 계정 정하기 | `PUT /databases/{id}/connection` `{user, password}` → 접속 정보와 같은 형식. `user`를 빼면 이름은 두고 비밀번호만 바꾼다. 이름은 소문자로 시작하는 소문자·숫자·`_` 3~32자 (`bad_login`), 비밀번호는 8~128자 (`bad_password`). 이 서버의 다른 DB가 쓰는 이름이면 `409 login_taken`. 바꾸면 붙어 있던 연결은 끊긴다 |
| 직접 접속 계정 지우기 | `DELETE /databases/{id}/connection` → 204. 다시 정할 때까지 직접 붙을 수 없다. HTTP API는 그대로 된다 |
| 복제 상태 | `GET /databases/{id}/replication` → `{node, epoch, seq, copies: [{node, alive, in_sync, identical}]}`. `epoch`는 주 노드가 바뀔 때마다 커진다. `in_sync`는 주 노드와 같은 쓰기까지 적용했다는 뜻이고, `identical`은 파일 내용이 같다는 뜻이다 |
| 복제본 다시 맞추기 | `POST /databases/{id}/replication` (내용이 다른 복제본에 파일을 다시 보낸 뒤 같은 형식으로 답한다) |

```bash
curl -X POST $B/databases/$ID/query -H "$H" -H 'Content-Type: application/json' \
  -d '{"sql":"INSERT INTO items (name, price) VALUES (?, ?)","params":["사과",1200]}'
```

응답:

```json
{ "columns": ["id", "name"], "rows": [[1, "사과"]], "truncated": false }
```

- 엔진은 DB마다 다르다 (`mariadb` 또는 `sqlite`). 요청과 응답의 형식은 같고 SQL 문법만 엔진을 따른다.
- `sql`에는 문장 하나만 실행된다. 여러 문장은 `batch`로 보내며, 전부 되거나 전부 안 된다.
- 값은 `params` 배열로 넘긴다. 바이너리는 `{"$blob": "<base64>"}`로 주고받는다.
- 쓰기 문장은 `changes`와 `lastInsertRowid`를 돌려준다.
- 결과가 행 수나 크기 상한을 넘으면 잘리고 `truncated`가 `true`가 된다.
- MariaDB 엔진: 정수와 실수는 숫자로, `DECIMAL`·날짜·시각은 글로, `BLOB`·`BINARY`는 `$blob`으로 온다. 표를 만들거나 고치는 문장은 MariaDB에서 되돌릴 수 없으므로 `batch` 안에 넣어도 그 문장까지는 남는다. 자기 DB 밖의 것(다른 DB, 계정, 서버 설정, 서버 파일)은 권한이 없어 거절된다. 복제 상태는 이 DB만이 아니라 MariaDB 전체의 것이고, `identical`은 내용을 직접 견준 것이 아니라 `in_sync`와 같은 뜻이다.
- SQLite 엔진에서 막혀 있는 것: `ATTACH`, `VACUUM`, 대부분의 `PRAGMA`, 확장 모듈, 임시 테이블, `BEGIN`·`COMMIT`. 테이블 구조를 보는 `PRAGMA table_info(…)` 같은 것은 된다.

| 오류 코드 | 뜻 |
|---|---|
| `sql_error` | SQL이 잘못됐다. `batch`에서는 `statement`에 몇 번째 문장인지 온다 |
| `sql_not_allowed` | 막혀 있는 SQL이다 |
| `query_timeout` | 제한 시간 안에 끝나지 않아 중단됐다. 쓰던 내용은 되돌려진다 |
| `database_full` | DB 크기 한도에 도달했다. MariaDB 엔진에서는 읽기, `DELETE`, `DROP TABLE`만 되고, 지워서 한도 아래로 내려오면 다시 쓸 수 있다 |
| `bad_engine` | 없는 엔진이거나 이 서버에 켜져 있지 않은 엔진이다 |
| `engine_unavailable` (503) | 서비스가 MariaDB에 닿지 못했다. `Retry-After` 뒤에 다시 한다 |
| `node_down` (503) | 따로 떠 있는 MariaDB에 붙여 쓰는 경우(`MARIADB_DSN`)에만 온다. 그 DB가 있는 노드가 꺼져 있다 |
| `quota_databases` | DB 개수 한도에 도달했다 |

### 파일 저장소

| 동작 | 요청 |
|---|---|
| 버킷 만들기 | `PUT /buckets/{bucket}` |
| 버킷 목록 | `GET /buckets` |
| 버킷 지우기 | `DELETE /buckets/{bucket}` (비어 있어야 한다) |
| 복제 상태 | `GET /buckets/{bucket}/replication` → `{objects, nodes: [{node, alive, missing}]}`. `missing`은 그 노드에 없는 파일 내용의 수이고, 답이 없으면 `null`이다 |
| 올리기 | `PUT /buckets/{bucket}/objects/{key}` (본문이 파일 내용) |
| 받기 | `GET /buckets/{bucket}/objects/{key}` |
| 목록 | `GET /buckets/{bucket}/objects?prefix=&after=&limit=` |
| 지우기 | `DELETE /buckets/{bucket}/objects/{key}` |

```bash
curl -X PUT $B/buckets/photos -H "$H"
curl -X PUT $B/buckets/photos/objects/2026/cat.png -H "$H" -H 'Content-Type: image/png' --data-binary @cat.png
curl $B/buckets/photos/objects/2026/cat.png -H "$H" -o cat.png
```

- 키에는 `/`를 쓸 수 있다. 같은 키에 다시 올리면 덮어쓴다.
- 올릴 때 준 `Content-Type`이 받을 때 그대로 온다. 받는 응답은 항상 내려받기(`attachment`)로 온다.
- 목록은 키 순서로 오고, 더 있으면 `next`에 다음 요청의 `after`로 쓸 값이 온다.

| 오류 코드 | 뜻 |
|---|---|
| `object_too_large` | 파일 하나의 크기 한도를 넘었다 |
| `quota_storage` | 계정의 저장 용량 한도를 넘는다 |
| `bucket_not_empty` | 비어 있지 않은 버킷을 지우려 했다 |

### 공통 오류

| 상태 | 코드 | 뜻 |
|---|---|---|
| 401 | `unauthorized` | API 키가 없거나 맞지 않는다. 로그인 세션이 끝났을 때도 이것이 온다 |
| 401 | `bad_credentials` | 아이디나 비밀번호가 맞지 않는다 |
| 403 | `account_suspended` | 운영자가 정지한 계정이다. 키, 세션, 로그인 모두에 온다 |
| 404 | `not_found` | 없거나, 다른 계정의 것이다 (둘은 구분되지 않는다) |
| 429 | `rate_limited` | 요청이 너무 잦다. `Retry-After` 헤더를 따른다 |
| 503 | `node_unavailable` | 이 DB의 주 노드가 답하지 않고, 아직 다른 노드가 이어받지 못했다. `Retry-After` 뒤에 다시 한다 |
| 503 | `not_replicated` | 다른 노드에 복제하지 못했다. DB 쓰기는 주 노드에 기록돼 있을 수 있다. MariaDB 엔진에서는 붙어 있는 복제본이 없을 때 쓰기를 실행하지 않고 바로 이것으로 답한다 (읽기는 된다) |
| 503 | `cluster_unavailable` | 과반수의 노드가 꺼져 있거나 리더가 바뀌는 중이다. `Retry-After` 뒤에 다시 한다 |
