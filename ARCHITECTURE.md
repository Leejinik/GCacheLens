# Architecture

## 레이어

```
main.go / app.go ........ Wails 부트스트랩 + IPC 표면 (exported App 메서드 → TS 바인딩)
cmd/galctl ............. 같은 internal 패키지를 쓰는 CLI (GUI 없이 검증 가능)
internal/profile ....... 클러스터 프로파일 저장/공유 (~/.galera-tester/profiles.json)
internal/galera ........ Wails 비의존 코어 도메인
```

`internal/galera`는 Wails/Frontend를 전혀 모른다. 그래서 CLI·GUI·테스트가 모두 같은 로직을 공유한다.

## galera 코어 파일

| 파일 | 책임 |
|---|---|
| `client.go` | 노드별 `*sql.DB` 풀(지연 오픈), donor 자동 선택 |
| `status.go` | `wsrep_*` 상태 조회 + `wsrep_provider_options`에서 gcache 옵션 파싱 |
| `predict.go` | **2단계 IST/SST 판정**(조인 위치 유효성 → donor 커버리지) + 헤드룸 |
| `throughput.go` | 두 샘플 간 seqno/hr·bytes/hr·bytes/writeset, IST 가능 최대 장애시간 |
| `opcost.go` | 동작 비용 델타 캡처(Begin/End 스냅샷), 라이브 gap |
| `ssh.go` | SSH 실행, grastate/galera_recovery 읽기, stop/start, IST/SST 모드 mutation |
| `recovery.go` | 에러로그에서 IST/SST 판별 + Synced 도달 시간 측정 |
| `bench.go` | kill→(gap 성장)→rejoin→측정 트라이얼, gcache 권장 계산 |

## 핵심 계산 (비자명한 결정)

- **bytes/seqno** = `gcache 유효크기 / (S_now − S_oldest)`. gcache는 *바이트* 링버퍼이므로
  같은 size라도 writeset이 크면 IST 창(seqno 수)이 짧아진다. 이 환산이 사이징의 핵심.
- **안전임계** = `S_oldest + ceil((S_now − S_oldest) × 0.008)`. Galera donor가 전송 중 purge를
  대비해 두는 여유분. 경계에서 SST로 기운다.
- **헤드룸 bytes** = `(victimSeqno − S_oldest) × bytes/seqno`. gcache는 바닥(oldest)부터 evict되므로
  이만큼 새로 써지면 victim 위치가 밀려나 IST 불가가 된다. → `÷ bytes/hour` = IST 가능 최대 장애시간.
- **IST/SST 모드** (bench): 현재 `startup.sh`는 재기동마다 SST를 강제하므로, IST를 측정하려면
  startup.sh를 우회해 clean stop + cache 보존으로 직접 재기동해야 한다. 같은 gap에서 두 모드를
  비교해 교차점을 찾는다.

## IPC 표면 (app.go)

- 프로파일: `ListProfiles / SaveProfile / DeleteProfile / ExportProfiles / ImportProfiles`
- Phase 1: `ClusterStatus / Predict / MeasureThroughput / BeginOp / EndOp`
- Phase 2: `ReadGrastate / LiveGap / RunBenchTrial / RecommendGCache`

`BeginOp`가 돌려준 `Sample`을 프론트가 보관했다가 `EndOp`에 그대로 되돌려준다(서버 무상태).
`clientFor(profileID)`는 프로파일 `UpdatedAt`이 바뀌면 캐시된 `*galera.Client`를 재생성한다.

## 재사용한 패턴

- `infra-diag/internal/connectors/mariadb.go` — `database/sql` + `go-sql-driver/mysql` 조회 패턴.
- `kafka-client/internal/profile` — 저장소 구조(원자적 tmp+rename, Export/Import).
- `kafka-client` — Wails `App` IPC·프론트 툴체인(Vite/React/TS) 템플릿.
