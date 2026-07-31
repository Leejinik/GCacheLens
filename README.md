# GCacheLens

MariaDB **Galera Cluster**의 노드 장애 복구가 **IST**(증분, 빠름)로 갈지 **SST**(전체, 느림)로 갈지
예측하고, 실제로 측정해서 **현장 규모별 최적 `gcache.size`를 산정**하는 테스트 도구.

- **Phase 1 (읽기전용, 안전):** "지금 노드를 내리면 IST? SST?", "IST 임계까지 남은 데이터/시간",
  쓰기 처리량, **실제 솔루션 동작당 seqno·bytes 비용** 측정.
- **Phase 2 (파괴적, TestOnly):** SSH로 노드 stop/start → IST vs SST 복구 시간 측정 →
  IST↔SST 교차점·권장 gcache.size 산출.

Wails GUI(조작) + Go 코어/CLI(`galctl`) 두 가지로 같은 로직을 제공한다.

> **처음 쓰는 분은 [매뉴얼.md](./매뉴얼.md)** — 프로파일 등록부터 예측·측정·벤치마크까지 단계별 사용법.

## IST vs SST 판정 원리

IST는 **두 조건이 동시에** 만족돼야 한다 (gcache.size 단독으로 결정되지 않음):

1. **조인 노드 위치 유효** — grastate에 `seqno ≥ 0` & cluster UUID 일치.
   현재 `startup.sh`는 재기동 시 `seqno:0`으로 리셋 → **gcache가 아무리 커도 SST** (개선과제 LIZ10-1299).
2. **Donor gcache 커버리지** — victim seqno `≥` donor `wsrep_local_cached_downto`(+0.8% 안전여유).

gcache가 버티는 양은 `gcache.size`(+`keep_pages_size`) ÷ **평균 writeset 크기**로 정해진다.
그래서 도구는 실제 동작의 writeset 비용을 측정해 사이징에 쓴다.

## 빌드

```bash
# GUI (Wails) — Windows
wails build                       # → build/bin/GCacheLens.exe

# GUI (Wails) — Linux
wails build -tags webkit2_41      # → build/bin/GCacheLens

# CLI
go build -o galctl.exe ./cmd/galctl
```

요구사항: Go 1.25+, Node.js, `wails` CLI (`go install github.com/wailsapp/wails/v2/cmd/wails@v2.12.0`).

### 리눅스 (Ubuntu 24.04 / 26.04)

빌드 의존성:

```bash
sudo apt install -y build-essential pkg-config libgtk-3-dev libwebkit2gtk-4.1-dev
```

`-tags webkit2_41`은 **필수**다. Ubuntu가 24.04에서 `webkit2gtk-4.0`을 걷어냈는데 Wails v2는
아직 pkg-config를 4.0으로 가리키고 있어서, 태그 없이는 `webkit2gtk-4.0.pc not found`로 실패한다.
(`wails doctor`도 같은 4.0 누락을 경고하지만 `build`는 확인하지 않으니 무시해도 된다.)

**크로스컴파일은 불가능하다.** Wails의 리눅스 백엔드는 cgo로 시스템 웹뷰를 링크하므로 각 타깃은
그 OS에서 빌드해야 한다. 실행 측에는 `libwebkit2gtk-4.1-0`, `libgtk-3-0t64`, `libsoup-3.0-0`이
필요한데(전체 `DT_NEEDED`는 glib/gtk3/webkit2gtk-4.1/soup3) Ubuntu 24.04+ 데스크톱에는 이미
있고, 서버/최소설치라면 `sudo apt install libwebkit2gtk-4.1-0`. 릴리즈 페이지 열기(BrowserOpenURL)는
`xdg-open`을 타므로 최소설치에는 `xdg-utils`도 필요하다. 폰트는 한글용 `fonts-noto-cjk`와
이모지용 `fonts-noto-color-emoji`(없으면 라벨의 이모지가 ▯로 보인다) — 둘 다 데스크톱 설치엔 기본 포함.

릴리즈 리눅스 바이너리는 CI가 **ubuntu-24.04**에서 빌드한다. 실행 가능 범위를 결정하는 관문이
둘이고 더 빡빡한 쪽이 이긴다 — glibc 2.34(→22.04+)와 `libwebkit2gtk-4.1.so.0`(24.04는 기본,
**22.04는 별도 설치 필요**). 22.04에도 SRU 백포트로 `libwebkit2gtk-4.1-0`(2.50.x)이 있어 실행은
되지만 기본은 4.0 계열이라 직접 깔아야 하고, GTK 패키지명도 `libgtk-3-0t64`가 아니라 `libgtk-3-0`이다.
26.04에서 직접 빌드한 바이너리는 그 머신의 최신 glibc에 링크되어 24.04에서 **실행되지 않으니**,
배포에는 CI 산출물을 쓰고 로컬 빌드는 개발용으로만 쓴다.

## CLI 사용 (`galctl`)

프로파일은 `~/.gcachelens/profiles.json`에 저장되며 GUI와 공유된다.

```bash
galctl profiles import cluster.json     # 프로파일 등록
galctl status     --profile liz-test    # 노드별 seqno / cachedDownto / gcache
galctl predict    --profile liz-test --victim db_2          # 지금 죽이면 IST? SST?
galctl throughput --profile liz-test --node db_1 --window 30s
galctl opcost     --profile liz-test --node db_1 --label "계정 생성" --count 10

# Phase 2 (profile.testOnly=true 필요, 파괴적)
galctl grastate   --profile liz-test --node db_2
galctl bench      --profile liz-test --victim db_2 --mode ist --target-gap 500000 --yes
galctl recommend  --bph 524288000 --hours 2          # bytes/hour, 목표 장애시간
```

### 프로파일 JSON 예시

```json
{
  "version": 1,
  "profiles": [{
    "name": "liz-test",
    "nodes": [
      {"name": "db_1", "host": "10.0.0.11", "role": "primary"},
      {"name": "db_2", "host": "10.0.0.12", "role": "secondary"},
      {"name": "db_3", "host": "10.0.0.13", "role": "garb"}
    ],
    "mysql": {"user": "root", "password": "secret"},
    "ssh":   {"user": "root", "keyPath": "C:\\Users\\me\\.ssh\\id_rsa"},
    "dataDir": "/data/mariadb-data",
    "errorLog": "/data/mariadb-log/mariadb.err",
    "testOnly": true
  }]
}
```

포트(3306/22)와 경로 기본값은 생략 가능. `role: "garb"` 노드는 SQL 대상에서 제외된다.

## 안전

- Phase 2의 모든 파괴적 작업(stop/start, SST-모드 mutation)은 `testOnly: true` 프로파일에서만 동작한다.
- GUI는 실행 전 확인 대화상자를 띄운다. **운영 클러스터에는 절대 TestOnly를 켜지 말 것.**
