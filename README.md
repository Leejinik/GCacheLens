# galera-tester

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
# GUI (Wails)
wails build          # → build/bin/galera-tester.exe

# CLI
go build -o galctl.exe ./cmd/galctl
```

요구사항: Go 1.25+, Node.js, `wails` CLI (`go install github.com/wailsapp/wails/v2/cmd/wails@latest`).

## CLI 사용 (`galctl`)

프로파일은 `~/.galera-tester/profiles.json`에 저장되며 GUI와 공유된다.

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
