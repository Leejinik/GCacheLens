import {useEffect, useMemo, useState} from 'react'
import * as App from '../wailsjs/go/main/App'

// ---- Loosely-typed mirrors of the Go structs (Wails sends plain JSON) ----
type Node = { name: string; host: string; mysqlPort: number; sshPort: number; role: string }
type Profile = {
  id: string; name: string; nodes: Node[]
  mysql: { user: string; password: string }
  ssh: { user: string; keyPath?: string; password?: string }
  dataDir: string; errorLog: string; testOnly: boolean
}
type GCache = { sizeBytes: number; sizeExplicit: boolean; recover: string; keepPagesSize: number; pageSize: number }
type NodeStatus = {
  node: string; reachable: boolean; err?: string; version: string
  clusterSize: number; clusterStatus: string; localStateComment: string; ready: boolean
  lastCommitted: number; cachedDownto: number; replicatedBytes: number; gcache: GCache
}
type Verdict = {
  method: string; reason: string; victim: string; victimSeqno: number; donor: string
  donorNow: number; donorOldest: number; safetyThreshold: number; windowSeqno: number
  headroomSeqno: number; bytesPerSeqno: number; headroomBytes: number; gcache: GCache
}
type Throughput = {
  node: string; windowSeconds: number; seqnoPerHour: number; bytesPerHour: number
  bytesPerSeqno: number; writesetsDelta: number
}
type OpCost = {
  label: string; count: number; deltaSeqno: number; deltaBytes: number
  seqnoPerUnit: number; bytesPerUnit: number
}
type Recovery = { method: string; synced: boolean; seconds: number; evidence: string }
type BenchResult = {
  mode: string; victim: string; donor: string; victimSeqnoAtKill: number
  targetGapSeqno: number; actualGapSeqno: number; gcacheSizeBytes: number; recovery: Recovery
}

function humanBytes(n: number): string {
  if (!isFinite(n) || n <= 0) return '0 B'
  const u = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']
  let i = 0
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++ }
  return `${n.toFixed(i === 0 ? 0 : 2)} ${u[i]}`
}
function fmtDur(hours: number): string {
  if (!isFinite(hours) || hours <= 0) return '—'
  if (hours < 1 / 60) return `${(hours * 3600).toFixed(0)}초`
  if (hours < 1) return `${(hours * 60).toFixed(0)}분`
  return `${hours.toFixed(2)}시간`
}

const emptyProfile = (): Profile => ({
  id: '', name: '', nodes: [{name: 'db_1', host: '', mysqlPort: 3306, sshPort: 22, role: 'primary'}],
  mysql: {user: 'root', password: ''}, ssh: {user: 'root', keyPath: '', password: ''},
  dataDir: '/data/mariadb-data', errorLog: '/data/mariadb-log/mariadb.err', testOnly: false,
})

export default function AppRoot() {
  const [profiles, setProfiles] = useState<Profile[]>([])
  const [selId, setSelId] = useState<string>('')
  const [tab, setTab] = useState<'dash' | 'opcost' | 'bench' | 'profile'>('dash')
  const [err, setErr] = useState<string>('')

  const selected = useMemo(() => profiles.find(p => p.id === selId), [profiles, selId])

  const reload = async () => {
    try {
      const ps = (await App.ListProfiles()) as unknown as Profile[]
      setProfiles(ps || [])
      if (!selId && ps && ps.length) setSelId(ps[0].id)
    } catch (e: any) { setErr(String(e)) }
  }
  useEffect(() => { reload() }, [])

  return (
    <div className="app">
      <div className="sidebar">
        <h1>Galera Tester</h1>
        <p className="subtitle">IST / SST 예측 · 사이징</p>
        {profiles.map(p => (
          <div key={p.id} className={'profile-item' + (p.id === selId ? ' active' : '')}
               onClick={() => setSelId(p.id)}>
            <div className="name">{p.name}</div>
            <div className="meta">{p.nodes.length} nodes {p.testOnly ? '· TEST' : ''}</div>
          </div>
        ))}
        <button className="secondary" style={{marginTop: 10, width: '100%'}}
                onClick={() => { setSelId(''); setTab('profile') }}>+ 새 프로파일</button>
      </div>

      <div className="main">
        {err && <div className="err">⚠ {err} <button className="secondary" onClick={() => setErr('')}>닫기</button></div>}
        <div className="tabs">
          <div className={'tab' + (tab === 'dash' ? ' active' : '')} onClick={() => setTab('dash')}>예측 / 상태</div>
          <div className={'tab' + (tab === 'opcost' ? ' active' : '')} onClick={() => setTab('opcost')}>동작 비용</div>
          <div className={'tab' + (tab === 'bench' ? ' active' : '')} onClick={() => setTab('bench')}>벤치마크</div>
          <div className={'tab' + (tab === 'profile' ? ' active' : '')} onClick={() => setTab('profile')}>프로파일</div>
        </div>

        {tab === 'dash' && (selected
          ? <Dashboard profile={selected} onErr={setErr}/>
          : <div className="muted">프로파일을 선택하세요.</div>)}
        {tab === 'opcost' && (selected
          ? <OpCostPanel profile={selected} onErr={setErr}/>
          : <div className="muted">프로파일을 선택하세요.</div>)}
        {tab === 'bench' && (selected
          ? <BenchPanel profile={selected} onErr={setErr}/>
          : <div className="muted">프로파일을 선택하세요.</div>)}
        {tab === 'profile' &&
          <ProfileEditor key={selId || 'new'} initial={selected} onSaved={async (id) => { await reload(); setSelId(id); setTab('dash') }}
                         onDeleted={async () => { setSelId(''); await reload() }} onErr={setErr}/>}
      </div>
    </div>
  )
}

// --------------------------------------------------------------------------

function Dashboard({profile, onErr}: {profile: Profile; onErr: (s: string) => void}) {
  const [statuses, setStatuses] = useState<NodeStatus[]>([])
  const sqlNodes = profile.nodes.filter(n => n.role !== 'garb')
  const [victim, setVictim] = useState<string>(sqlNodes[0]?.name || '')
  const [donor, setDonor] = useState<string>('')
  const [verdict, setVerdict] = useState<Verdict | null>(null)
  const [tput, setTput] = useState<Throughput | null>(null)
  const [tputNode, setTputNode] = useState<string>(sqlNodes[0]?.name || '')
  const [tputWin, setTputWin] = useState<number>(30000)
  const [busy, setBusy] = useState<string>('')

  const refresh = async () => {
    try { setStatuses((await App.ClusterStatus(profile.id)) as unknown as NodeStatus[]) }
    catch (e: any) { onErr(String(e)) }
  }
  useEffect(() => {
    refresh()
    const t = setInterval(refresh, 5000)
    return () => clearInterval(t)
  }, [profile.id])

  const doPredict = async () => {
    if (!victim) return
    setBusy('predict')
    try { setVerdict((await App.Predict(profile.id, victim, donor)) as unknown as Verdict) }
    catch (e: any) { onErr(String(e)); setVerdict(null) }
    finally { setBusy('') }
  }
  const doTput = async () => {
    if (!tputNode) return
    setBusy('tput')
    try { setTput((await App.MeasureThroughput(profile.id, tputNode, tputWin)) as unknown as Throughput) }
    catch (e: any) { onErr(String(e)) }
    finally { setBusy('') }
  }

  const maxOutage = verdict && tput && tput.bytesPerHour > 0
    ? verdict.headroomBytes / tput.bytesPerHour : 0

  return (
    <>
      <div className="card">
        <div className="row" style={{justifyContent: 'space-between'}}>
          <h2 style={{margin: 0}}>클러스터 상태 — {profile.name}</h2>
          <button className="secondary" onClick={refresh}>새로고침</button>
        </div>
        <table>
          <thead><tr>
            <th>노드</th><th>상태</th><th className="num">seqno (now)</th>
            <th className="num">cachedDownto</th><th className="num">window</th>
            <th>gcache.size</th><th>recover</th>
          </tr></thead>
          <tbody>
          {statuses.map(s => (
            <tr key={s.node}>
              <td><b>{s.node}</b></td>
              <td>{s.reachable
                ? <>{s.localStateComment} {s.ready ? '✅' : '⚠️'}</>
                : <span className="muted">{s.err || 'unreachable'}</span>}</td>
              <td className="num mono">{s.reachable ? s.lastCommitted : '—'}</td>
              <td className="num mono">{s.reachable ? s.cachedDownto : '—'}</td>
              <td className="num mono">{s.reachable ? (s.lastCommitted - s.cachedDownto) : '—'}</td>
              <td>{s.reachable ? humanBytes(s.gcache.sizeBytes) + (s.gcache.sizeExplicit ? '' : ' (기본)') : '—'}</td>
              <td>{s.reachable ? (s.gcache.recover || '—') : '—'}</td>
            </tr>
          ))}
          </tbody>
        </table>
      </div>

      <div className="card">
        <h2 style={{marginTop: 0}}>IST / SST 예측 (지금 죽이면?)</h2>
        <div className="row">
          <div className="field"><label>victim (내릴 노드)</label>
            <select value={victim} onChange={e => setVictim(e.target.value)}>
              {sqlNodes.map(n => <option key={n.name} value={n.name}>{n.name}</option>)}
            </select></div>
          <div className="field"><label>donor (선택)</label>
            <select value={donor} onChange={e => setDonor(e.target.value)}>
              <option value="">자동 (다른 노드)</option>
              {sqlNodes.filter(n => n.name !== victim).map(n => <option key={n.name} value={n.name}>{n.name}</option>)}
            </select></div>
          <div className="field"><label>&nbsp;</label>
            <button disabled={busy === 'predict'} onClick={doPredict}>{busy === 'predict' ? '예측 중…' : '예측'}</button></div>
        </div>

        {verdict && (
          <div style={{marginTop: 6}}>
            <span className={'badge ' + (verdict.method === 'IST' ? 'ist' : 'sst')}>{verdict.method}</span>
            <p className="muted" style={{marginTop: 8}}>{verdict.reason}</p>
            <div style={{marginTop: 10}}>
              <div className="kpi-box"><div className="kpi">{humanBytes(verdict.headroomBytes)}</div>
                <div className="kpi-label">SST 전까지 쓸 수 있는 데이터</div></div>
              <div className="kpi-box"><div className="kpi">{verdict.headroomSeqno.toLocaleString()}</div>
                <div className="kpi-label">헤드룸 (seqno)</div></div>
              <div className="kpi-box"><div className="kpi">{humanBytes(verdict.gcache.sizeBytes + verdict.gcache.keepPagesSize)}</div>
                <div className="kpi-label">gcache 유효 크기</div></div>
              {tput && <div className="kpi-box"><div className="kpi">{fmtDur(maxOutage)}</div>
                <div className="kpi-label">현재 속도 기준 IST 가능 최대 장애시간</div></div>}
            </div>
            <p className="muted mono" style={{fontSize: 12, marginTop: 8}}>
              donor={verdict.donor} now={verdict.donorNow} oldest={verdict.donorOldest} 안전임계={verdict.safetyThreshold} · bytes/seqno≈{verdict.bytesPerSeqno.toFixed(0)}
            </p>
          </div>
        )}
      </div>

      <div className="card">
        <h2 style={{marginTop: 0}}>쓰기 처리량 측정</h2>
        <div className="row">
          <div className="field"><label>노드</label>
            <select value={tputNode} onChange={e => setTputNode(e.target.value)}>
              {sqlNodes.map(n => <option key={n.name} value={n.name}>{n.name}</option>)}
            </select></div>
          <div className="field"><label>측정 시간</label>
            <select value={tputWin} onChange={e => setTputWin(Number(e.target.value))}>
              <option value={10000}>10초</option><option value={30000}>30초</option><option value={60000}>60초</option>
            </select></div>
          <div className="field"><label>&nbsp;</label>
            <button disabled={busy === 'tput'} onClick={doTput}>{busy === 'tput' ? '측정 중…' : '측정'}</button></div>
        </div>
        {tput && (
          <div style={{marginTop: 6}}>
            <div className="kpi-box"><div className="kpi">{tput.seqnoPerHour.toFixed(0)}</div><div className="kpi-label">seqno / 시간</div></div>
            <div className="kpi-box"><div className="kpi">{humanBytes(tput.bytesPerHour)}</div><div className="kpi-label">데이터 / 시간</div></div>
            <div className="kpi-box"><div className="kpi">{humanBytes(tput.bytesPerSeqno)}</div><div className="kpi-label">writeset 평균 크기</div></div>
          </div>
        )}
      </div>
    </>
  )
}

// --------------------------------------------------------------------------

function OpCostPanel({profile, onErr}: {profile: Profile; onErr: (s: string) => void}) {
  const sqlNodes = profile.nodes.filter(n => n.role !== 'garb')
  const [node, setNode] = useState<string>(sqlNodes[0]?.name || '')
  const [label, setLabel] = useState<string>('계정 생성')
  const [count, setCount] = useState<number>(1)
  const [begin, setBegin] = useState<any>(null)
  const [rows, setRows] = useState<OpCost[]>([])

  const start = async () => {
    try { setBegin(await App.BeginOp(profile.id, node)) } catch (e: any) { onErr(String(e)) }
  }
  const stop = async () => {
    try {
      const oc = (await App.EndOp(profile.id, node, begin, label, count)) as unknown as OpCost
      setRows(r => [oc, ...r]); setBegin(null)
    } catch (e: any) { onErr(String(e)) }
  }

  return (
    <div className="card">
      <h2 style={{marginTop: 0}}>동작 비용 측정 (실제 솔루션 동작 → Δseqno · Δbytes)</h2>
      <div className="hint">
        합성 INSERT 대신 실제 솔루션 동작의 비용을 잰다. <b>측정 시작</b> → 솔루션에서 동작 수행(계정 1·10·100개 등) → <b>측정 종료</b>.
        단위당 비용표가 현장 규모를 seqno·bytes로 환산해 gcache 사이징의 입력이 된다.
      </div>
      <div className="row">
        <div className="field"><label>관측 노드</label>
          <select value={node} onChange={e => setNode(e.target.value)}>
            {sqlNodes.map(n => <option key={n.name} value={n.name}>{n.name}</option>)}
          </select></div>
        <div className="field grow"><label>동작 이름</label>
          <input value={label} onChange={e => setLabel(e.target.value)}/></div>
        <div className="field"><label>수량</label>
          <input type="number" min={1} value={count} onChange={e => setCount(Number(e.target.value))} style={{width: 80}}/></div>
        <div className="field"><label>&nbsp;</label>
          {begin
            ? <button className="danger" onClick={stop}>측정 종료</button>
            : <button onClick={start}>측정 시작</button>}</div>
      </div>
      {begin && <p className="muted">⏺ 측정 중… 솔루션에서 “{label}” ×{count} 수행 후 [측정 종료]를 누르세요. (기준 seqno={begin.lastCommitted})</p>}

      <table style={{marginTop: 10}}>
        <thead><tr>
          <th>동작</th><th className="num">수량</th><th className="num">Δseqno</th><th className="num">Δbytes</th>
          <th className="num">seqno/건</th><th className="num">bytes/건</th>
        </tr></thead>
        <tbody>
        {rows.map((r, i) => (
          <tr key={i}>
            <td>{r.label}</td><td className="num">{r.count}</td>
            <td className="num mono">{r.deltaSeqno}</td><td className="num mono">{humanBytes(r.deltaBytes)}</td>
            <td className="num mono">{r.seqnoPerUnit.toFixed(2)}</td><td className="num mono">{humanBytes(r.bytesPerUnit)}</td>
          </tr>
        ))}
        {rows.length === 0 && <tr><td colSpan={6} className="muted">아직 측정 결과가 없습니다.</td></tr>}
        </tbody>
      </table>
    </div>
  )
}

// --------------------------------------------------------------------------

function BenchPanel({profile, onErr}: {profile: Profile; onErr: (s: string) => void}) {
  const sqlNodes = profile.nodes.filter(n => n.role !== 'garb')
  const [victim, setVictim] = useState<string>(sqlNodes[0]?.name || '')
  const [donor, setDonor] = useState<string>('')
  const [mode, setMode] = useState<'ist' | 'sst'>('ist')
  const [targetGap, setTargetGap] = useState<number>(0)
  const [running, setRunning] = useState(false)
  const [results, setResults] = useState<BenchResult[]>([])

  // gcache sizing calculator
  const [bph, setBph] = useState<number>(0)
  const [hours, setHours] = useState<number>(2)
  const [margin, setMargin] = useState<number>(1.3)
  const [rec, setRec] = useState<string>('')

  const run = async () => {
    if (!profile.testOnly) { onErr('이 프로파일은 TestOnly 가 아닙니다 — 파괴적 벤치마크가 차단됩니다.'); return }
    if (!confirm(`${victim} 의 mariadb 를 ${mode.toUpperCase()} 모드로 stop/start 합니다. 진행할까요?`)) return
    setRunning(true)
    try {
      const r = (await App.RunBenchTrial(profile.id, victim, donor, mode, targetGap, 1800, 1800)) as unknown as BenchResult
      setResults(rs => [r, ...rs])
    } catch (e: any) { onErr(String(e)) }
    finally { setRunning(false) }
  }
  const recommend = async () => {
    try {
      const r: any = await App.RecommendGCache(bph, hours, margin)
      setRec(`권장 gcache.size ≈ ${humanBytes(r.recommendedBytes)}  (= ${humanBytes(r.bytesPerHour)}/hr × ${r.targetHours}h × ${r.marginFactor})`)
    } catch (e: any) { onErr(String(e)) }
  }

  return (
    <>
      <div className="card">
        <h2 style={{marginTop: 0}}>벤치마크 — kill → rejoin → IST/SST 시간 측정</h2>
        {!profile.testOnly && <div className="err">이 프로파일은 TestOnly 가 아닙니다. 프로파일 편집에서 TestOnly 를 켜야 실행됩니다.</div>}
        <div className="hint">
          <b>IST 모드</b>: clean stop + galera.cache 보존 → IST 유도 (LIZ10-1299 개선 동작). &nbsp;
          <b>SST 모드</b>: seqno:0 리셋 + cache 삭제 → SST 강제 (현재 startup.sh 동작). &nbsp;
          target-gap을 주면 victim 정지 후 donor가 그만큼 진행할 때까지(실제 부하로) 기다렸다 재기동한다.
        </div>
        <div className="row">
          <div className="field"><label>victim</label>
            <select value={victim} onChange={e => setVictim(e.target.value)}>
              {sqlNodes.map(n => <option key={n.name} value={n.name}>{n.name}</option>)}
            </select></div>
          <div className="field"><label>donor</label>
            <select value={donor} onChange={e => setDonor(e.target.value)}>
              <option value="">자동</option>
              {sqlNodes.filter(n => n.name !== victim).map(n => <option key={n.name} value={n.name}>{n.name}</option>)}
            </select></div>
          <div className="field"><label>모드</label>
            <select value={mode} onChange={e => setMode(e.target.value as any)}>
              <option value="ist">IST</option><option value="sst">SST</option>
            </select></div>
          <div className="field"><label>target-gap (seqno, 0=즉시)</label>
            <input type="number" min={0} value={targetGap} onChange={e => setTargetGap(Number(e.target.value))} style={{width: 130}}/></div>
          <div className="field"><label>&nbsp;</label>
            <button className="danger" disabled={running || !profile.testOnly} onClick={run}>
              {running ? '실행 중… (수분~수시간)' : '트라이얼 실행'}</button></div>
        </div>

        <table style={{marginTop: 10}}>
          <thead><tr>
            <th>모드</th><th>victim</th><th>donor</th><th className="num">gap(seqno)</th>
            <th className="num">gcache</th><th>method</th><th className="num">복구시간</th><th>synced</th>
          </tr></thead>
          <tbody>
          {results.map((r, i) => (
            <tr key={i}>
              <td>{r.mode.toUpperCase()}</td><td>{r.victim}</td><td>{r.donor}</td>
              <td className="num mono">{r.actualGapSeqno}</td><td className="num">{humanBytes(r.gcacheSizeBytes)}</td>
              <td><span className={'badge ' + (r.recovery.method === 'IST' ? 'ist' : r.recovery.method === 'SST' ? 'sst' : 'warn')}>{r.recovery.method}</span></td>
              <td className="num mono">{r.recovery.seconds.toFixed(1)}s</td>
              <td>{r.recovery.synced ? '✅' : '⚠️'}</td>
            </tr>
          ))}
          {results.length === 0 && <tr><td colSpan={8} className="muted">아직 트라이얼 결과가 없습니다.</td></tr>}
          </tbody>
        </table>
      </div>

      <div className="card">
        <h2 style={{marginTop: 0}}>gcache.size 권장 계산</h2>
        <div className="hint">현장 쓰기속도(동작 비용/처리량 측정값)와 목표 장애 창으로 gcache.size 하한을 계산한다.</div>
        <div className="row">
          <div className="field"><label>bytes/hour</label>
            <input type="number" value={bph} onChange={e => setBph(Number(e.target.value))} style={{width: 160}}/></div>
          <div className="field"><label>목표 장애시간(h)</label>
            <input type="number" value={hours} onChange={e => setHours(Number(e.target.value))} style={{width: 90}}/></div>
          <div className="field"><label>여유계수</label>
            <input type="number" step={0.1} value={margin} onChange={e => setMargin(Number(e.target.value))} style={{width: 80}}/></div>
          <div className="field"><label>&nbsp;</label><button onClick={recommend}>계산</button></div>
        </div>
        {rec && <p className="kpi" style={{fontSize: 18}}>{rec}</p>}
      </div>
    </>
  )
}

// --------------------------------------------------------------------------

function ProfileEditor({initial, onSaved, onDeleted, onErr}: {
  initial?: Profile; onSaved: (id: string) => void; onDeleted: () => void; onErr: (s: string) => void
}) {
  const [p, setP] = useState<Profile>(initial ? JSON.parse(JSON.stringify(initial)) : emptyProfile())
  const set = (patch: Partial<Profile>) => setP(prev => ({...prev, ...patch}))
  const setNode = (i: number, patch: Partial<Node>) =>
    setP(prev => ({...prev, nodes: prev.nodes.map((n, j) => j === i ? {...n, ...patch} : n)}))

  const save = async () => {
    try { const saved = (await App.SaveProfile(p as any)) as unknown as Profile; onSaved(saved.id) }
    catch (e: any) { onErr(String(e)) }
  }
  const del = async () => {
    if (!p.id) return
    try { await App.DeleteProfile(p.id); onDeleted() } catch (e: any) { onErr(String(e)) }
  }
  const exportAll = async () => {
    try {
      const json = await App.ExportProfiles()
      await navigator.clipboard.writeText(json)
      onErr('내보내기 JSON을 클립보드에 복사했습니다.')
    } catch (e: any) { onErr(String(e)) }
  }
  const importAll = async () => {
    const txt = prompt('붙여넣을 프로파일 JSON:')
    if (!txt) return
    try { const n = await App.ImportProfiles(txt); onErr(`${n}개 프로파일을 가져왔습니다.`); onSaved(p.id || '') }
    catch (e: any) { onErr(String(e)) }
  }

  return (
    <div className="card">
      <h2 style={{marginTop: 0}}>{p.id ? '프로파일 편집' : '새 프로파일'}</h2>
      <div className="row">
        <div className="field grow"><label>이름</label>
          <input value={p.name} onChange={e => set({name: e.target.value})}/></div>
        <div className="field"><label>TestOnly (Phase 2 파괴적 작업 허용)</label>
          <input type="checkbox" checked={p.testOnly} onChange={e => set({testOnly: e.target.checked})}/></div>
      </div>
      <div className="row">
        <div className="field grow"><label>DataDir</label>
          <input value={p.dataDir} onChange={e => set({dataDir: e.target.value})}/></div>
        <div className="field grow"><label>ErrorLog</label>
          <input value={p.errorLog} onChange={e => set({errorLog: e.target.value})}/></div>
      </div>
      <div className="row">
        <div className="field"><label>MySQL 사용자</label>
          <input value={p.mysql.user} onChange={e => set({mysql: {...p.mysql, user: e.target.value}})}/></div>
        <div className="field"><label>MySQL 비밀번호</label>
          <input type="password" value={p.mysql.password} onChange={e => set({mysql: {...p.mysql, password: e.target.value}})}/></div>
        <div className="field"><label>SSH 사용자</label>
          <input value={p.ssh.user} onChange={e => set({ssh: {...p.ssh, user: e.target.value}})}/></div>
        <div className="field grow"><label>SSH 키 경로 (또는 비밀번호)</label>
          <input value={p.ssh.keyPath} onChange={e => set({ssh: {...p.ssh, keyPath: e.target.value}})}/></div>
      </div>

      <h2>노드</h2>
      <table>
        <thead><tr><th>이름</th><th>호스트</th><th>MySQL</th><th>SSH</th><th>역할</th><th></th></tr></thead>
        <tbody>
        {p.nodes.map((n, i) => (
          <tr key={i}>
            <td><input value={n.name} onChange={e => setNode(i, {name: e.target.value})} style={{width: 90}}/></td>
            <td><input value={n.host} onChange={e => setNode(i, {host: e.target.value})} style={{width: 160}}/></td>
            <td><input type="number" value={n.mysqlPort} onChange={e => setNode(i, {mysqlPort: Number(e.target.value)})} style={{width: 80}}/></td>
            <td><input type="number" value={n.sshPort} onChange={e => setNode(i, {sshPort: Number(e.target.value)})} style={{width: 70}}/></td>
            <td><select value={n.role} onChange={e => setNode(i, {role: e.target.value})}>
              <option value="primary">primary</option><option value="secondary">secondary</option><option value="garb">garb</option>
            </select></td>
            <td><button className="danger" onClick={() => setP(prev => ({...prev, nodes: prev.nodes.filter((_, j) => j !== i)}))}>삭제</button></td>
          </tr>
        ))}
        </tbody>
      </table>
      <button className="secondary" style={{marginTop: 8}}
              onClick={() => setP(prev => ({...prev, nodes: [...prev.nodes, {name: `db_${prev.nodes.length + 1}`, host: '', mysqlPort: 3306, sshPort: 22, role: 'secondary'}]}))}>
        + 노드 추가</button>

      <div className="row" style={{marginTop: 18}}>
        <button onClick={save}>저장</button>
        {p.id && <button className="danger" onClick={del}>삭제</button>}
        <div className="grow"/>
        <button className="secondary" onClick={exportAll}>전체 내보내기(복사)</button>
        <button className="secondary" onClick={importAll}>가져오기(붙여넣기)</button>
      </div>
    </div>
  )
}
