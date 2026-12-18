import {useEffect, useMemo, useRef, useState} from 'react'
import * as App from '../wailsjs/go/main/App'
import {EventsOn} from '../wailsjs/runtime'
import {updater} from '../wailsjs/go/models'
import {Markdown} from './markdown'

// Guards the mount-once startup effect against React 18 StrictMode double-invoke
// so AutoUpdate() (which may apply + quit) runs at most once per process.
let autoApplyFired = false

// If the app is still alive this long after "installing…" was shown, quitting
// was blocked (the installer waits 30 s, then gives up without changing
// anything) — the backend allows another try after the same 45 s.
const INSTALL_STUCK_MS = 45_000
const INSTALL_STUCK_NOTE = '업데이트가 끝나지 않았어요. 다시 눌러 주세요'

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
  node: string; windowSeconds: number; deltaSeqno: number; deltaBytes: number
  seqnoPerHour: number; bytesPerHour: number; bytesPerSeqno: number; writesetsDelta: number
}
type KillResult = {
  victim: string; donor: string; victimSeqno: number; victimUuid: string; stoppedAt: string
  alreadyDown: boolean; source: string
}
type Gap = {
  donor: string; donorNow: number; donorOldest: number; victimSeqno: number
  gapSeqno: number; safetyThreshold: number; wouldSst: boolean
  bytesPerSeqno: number; headroomBytes: number; headroomSeqno: number
}
type RecoveryStatus = {
  reachable: boolean; ready: boolean; state: string; synced: boolean
  method: string; evidence: string; dataDirBytes: number
}
type NICInfo = {iface: string; speedMbit: number}
type Result = {
  id: string; name: string; profileName: string; victim: string; donor: string
  method: string; predictedMethod: string; forced: string; gapSeqno: number; gapBytes: number
  gcacheBytes: number; seconds: number; evidence: string; createdAt: string
  receivedBytes: number; dataDirBytes: number; avgMBps: number; peakMBps: number
  nicMbit: number; iface: string
}

type Sample = {at: string; lastCommitted: number; replicatedBytes: number; receivedBytes: number; replicated: number}
type MonitorData = {
  elapsedSec: number; cumAvgBps: number; instBps: number
  cumSeqnoPerSec: number; avgWsSize: number; totalBytes: number; totalSeq: number
}

function humanBytes(n: number): string {
  if (!isFinite(n) || n <= 0) return '0 B'
  const u = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']
  let i = 0
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++ }
  return `${n.toFixed(i === 0 ? 0 : 2)} ${u[i]}`
}
function fmtDuration(seconds: number): string {
  if (!isFinite(seconds) || seconds <= 0) return '—'
  if (seconds < 60) return `${seconds.toFixed(0)}초`
  if (seconds < 3600) return `${Math.floor(seconds / 60)}분 ${Math.round(seconds % 60)}초`
  const h = Math.floor(seconds / 3600), m = Math.round((seconds % 3600) / 60)
  return `${h}시간 ${m}분`
}

const emptyProfile = (): Profile => ({
  id: '', name: '', nodes: [{name: 'db_1', host: '', mysqlPort: 3306, sshPort: 22, role: 'primary'}],
  mysql: {user: 'root', password: ''}, ssh: {user: 'root', keyPath: '', password: ''},
  dataDir: '/data/mariadb-data', errorLog: '/data/mariadb-log/mariadb.err', testOnly: false,
})

export default function AppRoot() {
  const [profiles, setProfiles] = useState<Profile[]>([])
  const [selId, setSelId] = useState<string>('')
  const [tab, setTab] = useState<'dash' | 'destruct' | 'results' | 'profile'>('dash')
  const [err, setErr] = useState<string>('')
  const [manual, setManual] = useState<string | null>(null)

  // Auto-update UI state.
  const [version, setVersion] = useState<string>('')
  const [manualUpdate, setManualUpdate] = useState<updater.UpdateInfo | null>(null)
  const [applying, setApplying] = useState<string | null>(null)
  const [updateReason, setUpdateReason] = useState('') // why it was not auto-installed
  const [canInstall, setCanInstall] = useState(false) // Windows: installs in-app; else opens the release page
  const [updateStuck, setUpdateStuck] = useState(false) // last install did not finish → pill says so
  const installTimer = useRef<number | undefined>(undefined)

  // Sticky "installing…" message: the app quits in a moment. If it is still
  // alive after INSTALL_STUCK_MS, quitting was blocked and nothing was
  // installed — drop the message and bring the manual pill back.
  const showInstalling = (info: updater.UpdateInfo) => {
    setApplying('새 버전 ' + (info?.latestVersion ?? '') + ' 설치 중… 잠시 후 다시 켜집니다')
    window.clearTimeout(installTimer.current)
    const giveUp = () => {
      window.clearTimeout(installTimer.current)
      offCancelled()
      setApplying(null)
      setManualUpdate(info)
      setUpdateStuck(true)
    }
    // The backend stays open (and emits this) when the installer died before
    // this app quit; otherwise the timer covers a quit that was blocked.
    const offCancelled = EventsOn('update:cancelled', giveUp)
    installTimer.current = window.setTimeout(giveUp, INSTALL_STUCK_MS)
  }
  const [releaseNotes, setReleaseNotes] = useState<{version: string; notes: string} | null>(null)

  // Mount-once: show version, pop any stashed release notes, then run the
  // guarded silent auto-update path.
  useEffect(() => {
    if (autoApplyFired) return
    autoApplyFired = true
    ;(async () => {
      try { const v = await App.GetCurrentVersion(); if (v) setVersion(v) } catch {}
      try {
        const notes = await App.GetPendingReleaseNotes()
        if (notes?.version) setReleaseNotes({version: notes.version, notes: notes.notes ?? ''})
      } catch {}
      // Startup update: if a newer build exists the backend downloads it,
      // verifies it and hands off to the new exe (applying=true → this app
      // quits in a moment). If it could not auto-install, show the manual
      // "update now" pill (blocked=true, reason in the tooltip).
      try { setCanInstall(await App.UpdateInstallSupported()) } catch {}
      try {
        const r = await App.AutoUpdate()
        if (r?.applying) {
          showInstalling(r.info)
        } else if (r?.info?.available) {
          setManualUpdate(r.info)
          setUpdateReason(r.reason ?? '')
        }
      } catch {}
    })()
  }, [])

  const applyManualUpdate = async () => {
    if (!manualUpdate) return
    setUpdateStuck(false)
    if (!canInstall) {
      // Linux/macOS: only opens the release page; the app keeps running.
      setApplying('브라우저에서 다운로드 페이지를 엽니다… ' + (manualUpdate.latestVersion ?? ''))
      try {
        await App.ApplyUpdate(manualUpdate)
      } catch (e: any) {
        setErr(typeof e === 'string' ? e : (e?.message ?? String(e)))
      }
      window.setTimeout(() => setApplying(null), 3000)
      return
    }
    try {
      showInstalling(manualUpdate)
      await App.ApplyUpdate(manualUpdate) // installs and quits; on failure opens the release page
    } catch (e: any) {
      window.clearTimeout(installTimer.current)
      setErr(typeof e === 'string' ? e : (e?.message ?? String(e))); setApplying(null)
    }
  }

  const dismissReleaseNotes = async () => {
    setReleaseNotes(null)
    try { await App.MarkReleaseNotesSeen() } catch {}
  }

  // Continuous write-load monitor — runs the whole time a profile is selected,
  // regardless of which tab is shown.
  const [monitor, setMonitor] = useState<MonitorData | null>(null)
  const monBaseRef = useRef<{t: number; bytes: number; seq: number} | null>(null)
  const monPrevRef = useRef<{t: number; bytes: number} | null>(null)
  useEffect(() => {
    monBaseRef.current = null; monPrevRef.current = null; setMonitor(null)
    if (!selId) return
    let stopped = false
    const tick = async () => {
      try {
        const s = (await App.SampleCluster(selId)) as unknown as Sample
        if (stopped) return
        const t = new Date(s.at).getTime()
        const bytes = (s.replicatedBytes || 0) + (s.receivedBytes || 0)
        if (!monBaseRef.current) monBaseRef.current = {t, bytes, seq: s.lastCommitted}
        const base = monBaseRef.current
        const elapsedSec = (t - base.t) / 1000
        const totalBytes = bytes - base.bytes
        const totalSeq = s.lastCommitted - base.seq
        let instBps = 0
        if (monPrevRef.current) { const dt = (t - monPrevRef.current.t) / 1000; if (dt > 0) instBps = (bytes - monPrevRef.current.bytes) / dt }
        monPrevRef.current = {t, bytes}
        setMonitor({
          elapsedSec,
          cumAvgBps: elapsedSec > 0 ? totalBytes / elapsedSec : 0,
          instBps,
          cumSeqnoPerSec: elapsedSec > 0 ? totalSeq / elapsedSec : 0,
          avgWsSize: totalSeq > 0 ? totalBytes / totalSeq : 0,
          totalBytes, totalSeq,
        })
      } catch { /* node down etc. — keep trying */ }
    }
    tick()
    const iv = setInterval(tick, 5000)
    return () => { stopped = true; clearInterval(iv) }
  }, [selId])

  const openManual = async () => {
    try { setManual((await App.GetManual()) || '(매뉴얼을 불러오지 못했습니다)') }
    catch (e: any) { setErr(String(e)) }
  }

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
        <h1>GCacheLens</h1>
        <p className="subtitle">IST / SST 예측 · 사이징</p>
        {version && (
          <div style={{fontSize: 11, color: '#8b93a7', margin: '-4px 0 8px'}}>
            버전 {version}
          </div>
        )}
        {applying && (
          <div style={{
            fontSize: 12, background: '#1f6feb22', border: '1px solid #1f6feb',
            color: '#8ab4ff', borderRadius: 6, padding: '6px 8px', marginBottom: 8,
          }}>{applying}</div>
        )}
        {!applying && manualUpdate && (
          <button
            onClick={applyManualUpdate}
            title={canInstall
              ? (updateReason ? updateReason + '\n' : '') + '누르면 새 버전을 내려받아 설치하고 다시 켭니다'
              : '브라우저에서 릴리스 페이지를 열어 새 버전을 직접 내려받습니다'}
            style={{
              width: '100%', fontSize: 12, cursor: 'pointer',
              background: '#2ea04322', border: '1px solid #2ea043', color: '#5fd97a',
              borderRadius: 6, padding: '6px 8px', marginBottom: 8, textAlign: 'left',
            }}>
            ⬆️ 새 버전 {manualUpdate.latestVersion} —{' '}
            {updateStuck ? INSTALL_STUCK_NOTE : canInstall ? '지금 업데이트' : '다운로드'}
          </button>
        )}
        {profiles.map(p => (
          <div key={p.id} className={'profile-item' + (p.id === selId ? ' active' : '')}
               onClick={() => setSelId(p.id)}>
            <div className="name">{p.name}</div>
            <div className="meta">{p.nodes.length} nodes {p.testOnly ? '· TEST' : ''}</div>
          </div>
        ))}
        <button className="secondary" style={{marginTop: 10, width: '100%'}}
                onClick={() => { setSelId(''); setTab('profile') }}>+ 새 프로파일</button>
        <button className="secondary manual-btn" onClick={openManual}>📖 매뉴얼</button>
      </div>

      <div className="main">
        {err && <div className="err">⚠ {err} <button className="secondary" onClick={() => setErr('')}>닫기</button></div>}
        <div className="tabs">
          <div className={'tab' + (tab === 'dash' ? ' active' : '')} onClick={() => setTab('dash')}>예측 / 상태</div>
          <div className={'tab' + (tab === 'destruct' ? ' active' : '')} onClick={() => setTab('destruct')}>파괴검사</div>
          <div className={'tab' + (tab === 'results' ? ' active' : '')} onClick={() => setTab('results')}>결과</div>
          <div className={'tab' + (tab === 'profile' ? ' active' : '')} onClick={() => setTab('profile')}>프로파일</div>
        </div>

        {tab === 'dash' && (selected
          ? <Dashboard profile={selected} onErr={setErr} monitor={monitor}/>
          : <div className="muted">프로파일을 선택하세요.</div>)}
        {tab === 'destruct' && (selected
          ? <DestructivePanel profile={selected} onErr={setErr}/>
          : <div className="muted">프로파일을 선택하세요.</div>)}
        {tab === 'results' && <ResultsPanel onErr={setErr}/>}
        {tab === 'profile' &&
          <ProfileEditor key={selId || 'new'} initial={selected} onSaved={async (id) => { await reload(); setSelId(id); setTab('dash') }}
                         onDeleted={async () => { setSelId(''); await reload() }} onErr={setErr}/>}
      </div>

      {releaseNotes && (
        <div className="modal-overlay" onClick={dismissReleaseNotes}>
          <div className="modal" onClick={e => e.stopPropagation()}>
            <div className="modal-head">
              <h2 style={{margin: 0}}>🎉 업데이트 완료 — {releaseNotes.version}</h2>
              <button className="secondary" onClick={dismissReleaseNotes}>닫기 ✕</button>
            </div>
            <div className="modal-body markdown">
              <Markdown text={releaseNotes.notes || '(릴리스 노트가 없습니다)'}/>
            </div>
          </div>
        </div>
      )}

      {manual !== null && (
        <div className="modal-overlay" onClick={() => setManual(null)}>
          <div className="modal" onClick={e => e.stopPropagation()}>
            <div className="modal-head">
              <h2 style={{margin: 0}}>📖 사용 매뉴얼</h2>
              <button className="secondary" onClick={() => setManual(null)}>닫기 ✕</button>
            </div>
            <div className="modal-body markdown">
              <Markdown text={manual}/>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}

// --------------------------------------------------------------------------

function Dashboard({profile, onErr, monitor}: {profile: Profile; onErr: (s: string) => void; monitor: MonitorData | null}) {
  const [statuses, setStatuses] = useState<NodeStatus[]>([])
  const sqlNodes = profile.nodes.filter(n => n.role !== 'garb')
  const [victim, setVictim] = useState<string>(sqlNodes[0]?.name || '')
  const [donor, setDonor] = useState<string>('')
  const [busy, setBusy] = useState<string>('')

  // gcache.size recommender inputs
  const [downVal, setDownVal] = useState<number>(2)
  const [downUnit, setDownUnit] = useState<number>(3600) // seconds per unit
  const [margin, setMargin] = useState<number>(1.3)
  const [rateBasis, setRateBasis] = useState<'avg' | 'inst'>('avg')

  const refresh = async () => {
    try { setStatuses((await App.ClusterStatus(profile.id)) as unknown as NodeStatus[]) }
    catch (e: any) { onErr(String(e)) }
  }
  useEffect(() => {
    refresh()
    const t = setInterval(refresh, 5000)
    return () => clearInterval(t)
  }, [profile.id])

  const ref = statuses.find(s => s.reachable)
  const gcacheBytes = ref ? ref.gcache.sizeBytes + ref.gcache.keepPagesSize : 0

  // recommended gcache.size = write rate × desired downtime × margin
  const downtimeSec = downVal * downUnit
  const basisBps = monitor ? (rateBasis === 'avg' ? monitor.cumAvgBps : monitor.instBps) : 0
  const recommendedBytes = basisBps * downtimeSec * margin

  // SST recovery-time prediction — two independent estimates shown together.
  const [pred, setPred] = useState<
    {datasetBytes: number; nic: NICInfo | null; timeNic: number; timeMeas: number; measSource: string} | null>(null)
  const doPredict2 = async () => {
    setBusy('pred')
    try {
      const donorName = donor || sqlNodes.find(n => n.name !== victim)?.name || ''
      const datasetBytes = (await App.DataDirSize(profile.id, victim)) as unknown as number
      let nicInfo: NICInfo | null = null
      if (donorName) { try { nicInfo = (await App.NICSpeed(profile.id, victim, donorName)) as unknown as NICInfo } catch {} }
      const nicBps = nicInfo && nicInfo.speedMbit > 0 ? nicInfo.speedMbit * 1e6 / 8 * 0.70 : 0
      const timeNic = nicBps > 0 ? datasetBytes / nicBps : 0
      let timeMeas = 0, measSource = ''
      try {
        const rs = (await App.ListResults()) as unknown as Result[] || []
        const sstRs = rs.filter(r => (r.forced === 'sst' || r.method === 'SST') && r.avgMBps > 0)
        if (sstRs.length) { timeMeas = datasetBytes / sstRs[0].avgMBps; measSource = sstRs[0].name }
      } catch { /* ignore */ }
      setPred({datasetBytes, nic: nicInfo, timeNic, timeMeas, measSource})
    } catch (e: any) { onErr(String(e)) }
    finally { setBusy('') }
  }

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
        <h2 style={{marginTop: 0}}>쓰기 부하 모니터 (연결 후 누적)</h2>
        <div className="hint">
          연결된 순간부터 seqno·writeset 크기를 5초 간격으로 계속 기록합니다. 아래 평균 유입속도로,
          원하는 중단 시간을 IST로 버틸 <b>gcache.size</b> 를 추천합니다. (탭을 바꿔도 연결 내내 기록)
        </div>
        {!monitor ? (
          <p className="muted">측정 시작 중… (연결 직후 첫 샘플 대기)</p>
        ) : (
          <>
            <div>
              <div className="kpi-box"><div className="kpi">{humanBytes(monitor.cumAvgBps)}/s</div>
                <div className="kpi-label">누적 평균 writeset 유입</div></div>
              <div className="kpi-box"><div className="kpi">{humanBytes(monitor.instBps)}/s</div>
                <div className="kpi-label">최근(5초) 유입</div></div>
              <div className="kpi-box"><div className="kpi">{monitor.cumSeqnoPerSec.toFixed(2)}/s</div>
                <div className="kpi-label">seqno / sec</div></div>
              <div className="kpi-box"><div className="kpi">{humanBytes(monitor.avgWsSize)}</div>
                <div className="kpi-label">writeset 평균 크기</div></div>
            </div>
            <p className="muted" style={{fontSize: 12, marginTop: 8}}>
              측정 시간 {fmtDuration(monitor.elapsedSec)} · 누적 {monitor.totalSeq.toLocaleString()} seqno
              {monitor.totalSeq < 10 && <span className="badge warn" style={{marginLeft: 8}}>표본 적음 — 잠시 더 기록하세요</span>}
            </p>

            <h2>gcache.size 추천</h2>
            <div className="row">
              <div className="field"><label>버틸 중단 시간</label>
                <input type="number" min={0} value={downVal} onChange={e => setDownVal(Number(e.target.value))} style={{width: 90}}/></div>
              <div className="field"><label>단위</label>
                <select value={downUnit} onChange={e => setDownUnit(Number(e.target.value))}>
                  <option value={60}>분</option><option value={3600}>시간</option><option value={86400}>일</option>
                </select></div>
              <div className="field"><label>속도 기준</label>
                <select value={rateBasis} onChange={e => setRateBasis(e.target.value as any)}>
                  <option value="avg">누적 평균</option><option value="inst">최근(5초)</option>
                </select></div>
              <div className="field"><label>여유계수</label>
                <input type="number" step={0.1} value={margin} onChange={e => setMargin(Number(e.target.value))} style={{width: 80}}/></div>
            </div>
            <div style={{marginTop: 6}}>
              <div className="kpi-box"><div className="kpi" style={{color: '#9ae6b4'}}>{humanBytes(recommendedBytes)}</div>
                <div className="kpi-label">추천 gcache.size</div></div>
              <div className="kpi-box"><div className="kpi">{humanBytes(monitor.totalBytes)}</div>
                <div className="kpi-label">누적 변경량 (연결 후 총합)</div></div>
              <div className="kpi-box"><div className="kpi" style={{fontSize: 16}}>{humanBytes(gcacheBytes)}</div>
                <div className="kpi-label">현재 적용값</div></div>
            </div>
            <p className="muted" style={{fontSize: 12, marginTop: 8}}>
              계산식: {rateBasis === 'avg' ? '누적 평균' : '최근'} {humanBytes(basisBps)}/s × {fmtDuration(downtimeSec)} × {margin} = <b>{humanBytes(recommendedBytes)}</b>.
              {recommendedBytes > gcacheBytes && gcacheBytes > 0 &&
                <b style={{color: '#feb2b2'}}> 현재 gcache({humanBytes(gcacheBytes)})보다 큼 → 늘려야 그 시간만큼 IST 유지됩니다.</b>}
            </p>
          </>
        )}
      </div>

      <div className="card">
        <h2 style={{marginTop: 0}}>복구 시간 예측 (SST 기준, 실측 없이)</h2>
        <div className="hint">
          SST는 전체 데이터셋을 전송한다. 대상 노드의 datadir 크기와 NIC 대역폭으로 예측한다.
          (A·B 두 값은 서로 독립이며 함께 표시됩니다.)
        </div>
        <div className="row">
          <div className="field"><label>대상 노드</label>
            <select value={victim} onChange={e => setVictim(e.target.value)}>
              {sqlNodes.map(n => <option key={n.name} value={n.name}>{n.name}</option>)}
            </select></div>
          <div className="field"><label>NIC 경로 donor</label>
            <select value={donor} onChange={e => setDonor(e.target.value)}>
              <option value="">자동 (다른 노드)</option>
              {sqlNodes.filter(n => n.name !== victim).map(n => <option key={n.name} value={n.name}>{n.name}</option>)}
            </select></div>
          <div className="field"><label>&nbsp;</label>
            <button disabled={busy === 'pred'} onClick={doPredict2}>{busy === 'pred' ? '계산 중…' : '예측 계산'}</button></div>
        </div>
        {pred && (
          <>
            <p className="muted" style={{marginTop: 10}}>
              전체 데이터셋(du): <b>{humanBytes(pred.datasetBytes)}</b>
              {pred.nic && ` · NIC ${pred.nic.speedMbit > 0 ? pred.nic.speedMbit + ' Mb/s' : '알수없음'}${pred.nic.iface ? ` (${pred.nic.iface})` : ''}`}
            </p>
            <div className="row" style={{alignItems: 'stretch', gap: 16}}>
              <div className="card" style={{flex: 1, margin: 0}}>
                <div className="kpi-label">A. NIC 대역폭 기반 (가용 70% 가정)</div>
                <div className="kpi" style={{marginTop: 4}}>
                  {pred.nic && pred.nic.speedMbit > 0 ? fmtDuration(pred.timeNic) : 'NIC 속도 알수없음'}</div>
                <p className="muted" style={{fontSize: 12, marginTop: 6}}>대역폭 가용 범위에 따라 차이가 날 수 있습니다.</p>
              </div>
              <div className="card" style={{flex: 1, margin: 0}}>
                <div className="kpi-label">B. 실측 SST 전송속도 기반</div>
                <div className="kpi" style={{marginTop: 4}}>
                  {pred.timeMeas > 0 ? fmtDuration(pred.timeMeas) : '실측 SST 결과 없음'}</div>
                <p className="muted" style={{fontSize: 12, marginTop: 6}}>
                  {pred.timeMeas > 0
                    ? `SST 시 mariadb 전송 속도를 통한 계산입니다 (실측: ${pred.measSource}). IST 특성상 seq 비교 등으로 시간이 더 소요될 수 있습니다.`
                    : '결과 탭에 저장된 SST 측정이 있으면 이 값이 채워집니다.'}</p>
              </div>
            </div>
          </>
        )}
      </div>
    </>
  )
}

// --------------------------------------------------------------------------

type RecResult = {
  method: string; predictedMethod: string; mismatch: boolean; seconds: number; evidence: string
  receivedBytes: number; dataDirBytes: number; avgMBps: number; peakMBps: number
}

function DestructivePanel({profile, onErr}: {profile: Profile; onErr: (s: string) => void}) {
  const sqlNodes = profile.nodes.filter(n => n.role !== 'garb')
  const [victim, setVictim] = useState<string>(sqlNodes[0]?.name || '')
  const [donor, setDonor] = useState<string>('')
  const [busy, setBusy] = useState(false)
  const [kill, setKill] = useState<KillResult | null>(null)
  const [gap, setGap] = useState<Gap | null>(null)
  const [elapsed, setElapsed] = useState<number>(0)

  // recovery measurement
  const [recovering, setRecovering] = useState(false)
  const [recArm, setRecArm] = useState<
    {startedAt: number; baselineLine: number; forced: boolean; predictedSst: boolean; gapSeqno: number; gapBytes: number; gcacheBytes: number} | null>(null)
  const [recStatus, setRecStatus] = useState<RecoveryStatus | null>(null)
  const [recResult, setRecResult] = useState<RecResult | null>(null)
  const [recElapsed, setRecElapsed] = useState<number>(0)
  const [saveName, setSaveName] = useState<string>('')
  const [saved, setSaved] = useState(false)

  // SST transfer metrics (datadir inflow + NIC)
  const [nic, setNic] = useState<NICInfo | null>(null)
  const [curDu, setCurDu] = useState<number>(0)
  const [instMBps, setInstMBps] = useState<number>(0)
  const duMinRef = useRef<number | null>(null)
  const duPrevRef = useRef<{b: number; t: number} | null>(null)
  const peakRef = useRef<number>(0)

  const resetMetrics = () => { duMinRef.current = null; duPrevRef.current = null; peakRef.current = 0; setCurDu(0); setInstMBps(0); setNic(null) }

  const monitoring = !!kill && !recovering && !recResult

  // poll the live gap every 3s while the node is down (before recovery)
  useEffect(() => {
    if (!monitoring || !kill) return
    let stopped = false
    const tick = async () => {
      try { const g = (await App.LiveGap(profile.id, kill.donor, kill.victimSeqno)) as unknown as Gap; if (!stopped) setGap(g) }
      catch { /* transient */ }
    }
    tick()
    const t = setInterval(tick, 3000)
    return () => { stopped = true; clearInterval(t) }
  }, [monitoring, kill])

  // elapsed-since-kill timer (while monitoring)
  useEffect(() => {
    if (!monitoring || !kill) return
    const base = new Date(kill.stoppedAt).getTime()
    const upd = () => setElapsed(Math.max(0, (Date.now() - base) / 1000))
    upd()
    const t = setInterval(upd, 1000)
    return () => clearInterval(t)
  }, [monitoring, kill])

  // recovery poll (1s) — primary signal: SQL Synced; secondary: log IST/SST
  useEffect(() => {
    if (!recovering || !recArm || !kill) return
    let stopped = false
    const tick = async () => {
      setRecElapsed(Math.max(0, (Date.now() - recArm.startedAt) / 1000))
      try {
        const s = (await App.PollRecovery(profile.id, kill.victim, recArm.baselineLine)) as unknown as RecoveryStatus
        if (stopped) return
        setRecStatus(s)

        // datadir inflow tracking (du -sb growth)
        const now = Date.now()
        if (s.dataDirBytes > 0) {
          if (duMinRef.current === null || s.dataDirBytes < duMinRef.current) duMinRef.current = s.dataDirBytes
          if (duPrevRef.current) {
            const dt = (now - duPrevRef.current.t) / 1000
            const inst = dt > 0 ? (s.dataDirBytes - duPrevRef.current.b) / dt : 0
            if (inst >= 0) { setInstMBps(inst); if (inst > peakRef.current) peakRef.current = inst }
          }
          duPrevRef.current = {b: s.dataDirBytes, t: now}
          setCurDu(s.dataDirBytes)
        }

        if (s.synced) {
          const secs = (now - recArm.startedAt) / 1000
          const finalDu = s.dataDirBytes || curDu
          const received = duMinRef.current !== null ? Math.max(0, finalDu - duMinRef.current) : finalDu
          const avg = secs > 0 ? received / secs : 0

          // What the test EXPECTED: forced/SST button → SST; IST measure → the
          // drift prediction at recovery (gap.wouldSst), default IST.
          const predicted = recArm.forced ? 'SST' : (recArm.predictedSst ? 'SST' : 'IST')

          // What ACTUALLY ran. Start from the log verdict, but cross-check with the
          // transferred volume — an IST only ships the catch-up gap (bounded by the
          // donor gcache window), so if we received far more than that, a full SST
          // ran regardless of what the log scan matched. Bytes are ground truth and
          // back up the (environment-fragile) log parsing.
          let actual = recArm.forced ? 'SST' : s.method
          const bytesSaySST = received > 0 && (
            (recArm.gcacheBytes > 0 && received > recArm.gcacheBytes * 1.5) ||
            (finalDu > 0 && received >= finalDu * 0.5))
          if (!recArm.forced && bytesSaySST) actual = 'SST'

          const mismatch = !recArm.forced && actual !== 'unknown' && actual !== predicted
          setRecResult({method: actual, predictedMethod: predicted, mismatch, seconds: secs, evidence: s.evidence,
            receivedBytes: received, dataDirBytes: finalDu, avgMBps: avg, peakMBps: peakRef.current})
          setSaveName(`${kill.victim} ${mismatch ? `${predicted}→${actual}` : actual} ${secs.toFixed(0)}s`)
          setRecovering(false)
        }
      } catch { /* transient — keep polling */ }
    }
    tick()
    const t = setInterval(tick, 1000)
    return () => { stopped = true; clearInterval(t) }
  }, [recovering, recArm, kill])

  const run = async () => {
    if (!profile.testOnly) { onErr('이 프로파일은 TestOnly 가 아닙니다 — 파괴검사가 차단됩니다.'); return }
    if (!confirm(`${victim} 의 mariadb 를 정지(이미 정지돼 있으면 grastate에서 위치 복원)하고 관찰을 시작합니다. 진행할까요?`)) return
    setBusy(true)
    try { const r = (await App.KillNode(profile.id, victim, donor)) as unknown as KillResult; setKill(r); setGap(null); setRecResult(null) }
    catch (e: any) { onErr(String(e)) }
    finally { setBusy(false) }
  }
  const recover = async () => {
    if (!kill) return
    if (!confirm(`${kill.victim} 를 다시 기동합니다 (재조인 → ${gap?.wouldSst ? 'SST' : 'IST'} 예상). 복구 시간을 측정합니다. 진행할까요?`)) return
    setBusy(true)
    try {
      const baseline = (await App.StartRecovery(profile.id, kill.victim)) as unknown as number
      const gapBytes = gap ? Math.round(gap.gapSeqno * gap.bytesPerSeqno) : 0
      const gcacheBytes = gap ? Math.round(gap.bytesPerSeqno * (gap.donorNow - gap.donorOldest)) : 0
      resetMetrics()
      setRecArm({startedAt: Date.now(), baselineLine: baseline, forced: false, predictedSst: !!gap?.wouldSst,
        gapSeqno: gap?.gapSeqno || 0, gapBytes, gcacheBytes})
      setRecStatus(null); setRecResult(null); setRecElapsed(0); setRecovering(true); setSaved(false)
      App.NICSpeed(profile.id, kill.victim, kill.donor).then(n => setNic(n as unknown as NICInfo)).catch(() => {})
    } catch (e: any) { onErr(String(e)) }
    finally { setBusy(false) }
  }
  // Force a full SST: wipe grastate.dat + galera.cache, start, measure.
  const runSST = async (target: string) => {
    if (!profile.testOnly) { onErr('이 프로파일은 TestOnly 가 아닙니다 — 파괴검사가 차단됩니다.'); return }
    if (!confirm(`${target} 의 grastate.dat + galera.cache 를 삭제하고 재기동해 SST(전체 스냅샷)를 강제 측정합니다. 진행할까요?`)) return
    setBusy(true)
    try {
      const k = (await App.KillNode(profile.id, target, donor).catch(() => null)) as unknown as KillResult | null
      // KillNode may fail if already down; we proceed regardless via StartSSTTest.
      const baseline = (await App.StartSSTTest(profile.id, target)) as unknown as number
      const donorName = (k && k.donor) || donor || ''
      if (k) setKill(k); else setKill({victim: target, donor: donorName, victimSeqno: 0, victimUuid: '', stoppedAt: new Date().toISOString(), alreadyDown: true, source: 'sst'} as KillResult)
      resetMetrics()
      setRecArm({startedAt: Date.now(), baselineLine: baseline, forced: true, predictedSst: true, gapSeqno: 0, gapBytes: 0, gcacheBytes: 0})
      setRecStatus(null); setRecResult(null); setRecElapsed(0); setRecovering(true); setSaved(false)
      if (donorName) App.NICSpeed(profile.id, target, donorName).then(n => setNic(n as unknown as NICInfo)).catch(() => {})
    } catch (e: any) { onErr(String(e)) }
    finally { setBusy(false) }
  }
  const saveResult = async () => {
    if (!kill || !recResult || !recArm) return
    const name = saveName.trim()
    if (!name) { onErr('결과 이름을 입력하세요.'); return }
    try {
      await App.SaveResult({
        id: '', name, profileName: profile.name, victim: kill.victim, donor: kill.donor,
        method: recResult.method, predictedMethod: recResult.predictedMethod, forced: recArm.forced ? 'sst' : '',
        gapSeqno: recArm.gapSeqno, gapBytes: recArm.gapBytes, gcacheBytes: recArm.gcacheBytes,
        seconds: recResult.seconds, evidence: recResult.evidence, createdAt: new Date().toISOString(),
        receivedBytes: recResult.receivedBytes, dataDirBytes: recResult.dataDirBytes,
        avgMBps: recResult.avgMBps, peakMBps: recResult.peakMBps,
        nicMbit: nic?.speedMbit || 0, iface: nic?.iface || '',
      } as any)
      setSaved(true)
    } catch (e: any) { onErr(String(e)) }
  }
  const reset = () => {
    setKill(null); setGap(null); setRecArm(null); setRecStatus(null); setRecResult(null)
    setRecovering(false); setSaved(false); setSaveName('')
  }

  const fmtElapsed = (s: number) => {
    const m = Math.floor(s / 60), sec = Math.floor(s % 60)
    return m > 0 ? `${m}분 ${sec}초` : `${sec}초`
  }

  let remainPct = 0
  if (gap) {
    const win = gap.donorNow - gap.donorOldest
    remainPct = win > 0 ? Math.max(0, Math.min(100, (gap.victimSeqno - gap.donorOldest) / win * 100)) : 0
  }
  const methodBadge = (m: string) =>
    'badge ' + (m === 'IST' ? 'ist' : m === 'SST' ? 'sst' : 'warn')

  return (
    <div className="card">
      <h2 style={{marginTop: 0}}>파괴검사 — 노드 정지 → 드리프트 관찰 → 재기동 복구시간 측정</h2>
      {!profile.testOnly && <div className="err">이 프로파일은 TestOnly 가 아닙니다. 프로파일 편집에서 TestOnly 를 켜야 실행됩니다.</div>}
      <div className="hint">
        선택 노드를 SSH 로 <b>정지</b> → 작업(write)하면 gcache에서 얼마나 벗어났는지 실시간 표시 →
        <b>재기동</b> 시 1초마다 wsrep 상태를 폴링해 <b>Synced 까지 시간</b>을 재고, 에러로그로 <b>IST/SST</b>를 판별합니다.
      </div>

      {/* IDLE */}
      {!kill && (
        <div className="row">
          <div className="field"><label>죽일 노드 (victim)</label>
            <select value={victim} onChange={e => setVictim(e.target.value)}>
              {sqlNodes.map(n => <option key={n.name} value={n.name}>{n.name}</option>)}
            </select></div>
          <div className="field"><label>관찰 donor</label>
            <select value={donor} onChange={e => setDonor(e.target.value)}>
              <option value="">자동</option>
              {sqlNodes.filter(n => n.name !== victim).map(n => <option key={n.name} value={n.name}>{n.name}</option>)}
            </select></div>
          <div className="field"><label>&nbsp;</label>
            <button className="danger" disabled={busy || !profile.testOnly} onClick={run}>
              {busy ? '정지 중…' : 'IST 측정 (정지 후 관찰)'}</button></div>
          <div className="field"><label>&nbsp;</label>
            <button className="danger" disabled={busy || !profile.testOnly} onClick={() => runSST(victim)}
              title="grastate.dat + galera.cache 삭제 후 재기동 → 전체 SST">
              {busy ? '…' : 'SST 강제 측정'}</button></div>
        </div>
      )}

      {/* MONITORING (down, before recovery) */}
      {monitoring && kill && (
        <>
          <div className="row" style={{justifyContent: 'space-between'}}>
            <div>
              <span className="badge sst">🔴 {kill.victim} {kill.alreadyDown ? '이미 정지됨' : '정지됨'}</span>
              <span className="muted mono" style={{marginLeft: 10, fontSize: 12}}>
                donor={kill.donor} · frozen seqno={kill.victimSeqno.toLocaleString()} ({kill.source}) · 경과 {fmtElapsed(elapsed)}</span>
            </div>
            <button className="danger" disabled={busy} onClick={recover}>재기동 + 복구시간 측정</button>
          </div>

          {gap ? (
            <>
              <div style={{marginTop: 14}}>
                <span className={'badge ' + (gap.wouldSst ? 'sst' : 'ist')} style={{fontSize: 14, padding: '5px 12px'}}>
                  지금 재기동하면 {gap.wouldSst ? 'SST' : 'IST'}</span>
              </div>
              <div style={{marginTop: 14}}>
                <div className="kpi-box"><div className="kpi">{gap.gapSeqno.toLocaleString()}</div>
                  <div className="kpi-label">쌓인 writeset (seqno)</div></div>
                <div className="kpi-box"><div className="kpi">{humanBytes(gap.gapSeqno * gap.bytesPerSeqno)}</div>
                  <div className="kpi-label">정지 후 변경량 (추정)</div></div>
                <div className="kpi-box"><div className="kpi">{gap.wouldSst ? '0' : gap.headroomSeqno.toLocaleString()}</div>
                  <div className="kpi-label">남은 IST 여유 (seqno)</div></div>
                <div className="kpi-box"><div className="kpi">{gap.wouldSst ? '—' : humanBytes(gap.headroomBytes)}</div>
                  <div className="kpi-label">남은 IST 여유 (변경량)</div></div>
              </div>
              <div style={{marginTop: 16}}>
                <div className="kpi-label" style={{marginBottom: 5}}>
                  gcache 내 victim 위치 — {remainPct.toFixed(0)}% 남음 (0% = gcache에서 밀려나 SST)</div>
                <div className="bar"><div className={'bar-fill ' + (gap.wouldSst ? 'bad' : 'good')} style={{width: `${remainPct}%`}}/></div>
              </div>
              <p className="muted mono" style={{fontSize: 12, marginTop: 12}}>
                donor now={gap.donorNow.toLocaleString()} · oldest(cachedDownto)={gap.donorOldest.toLocaleString()} · 안전임계={gap.safetyThreshold.toLocaleString()} · bytes/seqno≈{gap.bytesPerSeqno.toFixed(0)}
              </p>
            </>
          ) : <p className="muted" style={{marginTop: 12}}>드리프트 측정 중…</p>}
        </>
      )}

      {/* RECOVERING */}
      {recovering && kill && (
        <>
          <div className="row" style={{justifyContent: 'space-between'}}>
            <div>
              <span className="badge warn">🟡 {kill.victim} 재기동 중…</span>
              <span className="muted mono" style={{marginLeft: 10, fontSize: 12}}>경과 {fmtElapsed(recElapsed)}</span>
            </div>
          </div>
          <div style={{marginTop: 14}}>
            <div className="kpi-box"><div className="kpi">{fmtElapsed(recElapsed)}</div><div className="kpi-label">복구 경과</div></div>
            <div className="kpi-box"><div className="kpi">
              {recArm?.forced
                ? <span className="badge sst">SST (강제)</span>
                : <span className={methodBadge(recStatus?.method || 'unknown')}>{recStatus?.method || '판별중'}</span>}
            </div><div className="kpi-label">전송 방식 (로그)</div></div>
            <div className="kpi-box"><div className="kpi" style={{fontSize: 16}}>
              {recStatus?.reachable ? (recStatus.state || '...') : 'SQL 대기중'}</div>
              <div className="kpi-label">현재 상태</div></div>
          </div>
          <div style={{marginTop: 8}}>
            <div className="kpi-box"><div className="kpi">{humanBytes(curDu)}</div>
              <div className="kpi-label">datadir 현재 크기</div></div>
            <div className="kpi-box"><div className="kpi">{humanBytes(instMBps)}/s</div>
              <div className="kpi-label">실시간 유입 (du 증가)</div></div>
            <div className="kpi-box"><div className="kpi" style={{fontSize: 18}}>
              {nic ? (nic.speedMbit > 0 ? `${nic.speedMbit} Mb/s` : '알수없음') : '…'}</div>
              <div className="kpi-label">NIC 대역폭{nic?.iface ? ` (${nic.iface})` : ''}</div></div>
          </div>
          <p className="muted" style={{marginTop: 10}}>1초마다 폴링 중 — <b>Synced</b> 되면 완료로 기록합니다. datadir 크기/유입속도는 <code>du -sb</code>, NIC는 <code>ethtool</code> 기준. (SST면 한동안 SQL 미응답이 정상)</p>
        </>
      )}

      {/* DONE */}
      {recResult && kill && (
        <>
          <div style={{marginTop: 6}}>
            <span className={methodBadge(recResult.method)} style={{fontSize: 15, padding: '5px 12px'}}>
              {recResult.method === 'unknown' ? '복구 완료 (방식 판별 실패)' : `${recResult.method} 복구 완료`}</span>
            {recResult.mismatch &&
              <span className="badge warn" style={{fontSize: 13, padding: '5px 12px', marginLeft: 8}}
                title="IST 로 검사했지만 donor 가 gcache 로 위치를 채우지 못해 전체 SST 로 복구됐습니다. gcache.size 가 부족하거나 정지 중 변경량이 많았다는 신호입니다.">
                ⚠ {recResult.predictedMethod} 예상 → {recResult.method} 실측 (IST 실패·SST 폴백)</span>}
          </div>
          <div style={{marginTop: 14}}>
            <div className="kpi-box"><div className="kpi">{recResult.seconds.toFixed(1)}초</div>
              <div className="kpi-label">{recResult.method} 복구 시간 (Synced까지)</div></div>
            <div className="kpi-box"><div className="kpi">{humanBytes(recResult.receivedBytes)}</div>
              <div className="kpi-label">받은 데이터 (datadir 증가분)</div></div>
            <div className="kpi-box"><div className="kpi">{humanBytes(recResult.avgMBps)}/s</div>
              <div className="kpi-label">평균 유입</div></div>
            <div className="kpi-box"><div className="kpi">{humanBytes(recResult.peakMBps)}/s</div>
              <div className="kpi-label">피크 유입</div></div>
          </div>
          <div style={{marginTop: 8}}>
            <div className="kpi-box"><div className="kpi" style={{fontSize: 18}}>{humanBytes(recResult.dataDirBytes)}</div>
              <div className="kpi-label">datadir 최종 크기</div></div>
            {nic && nic.speedMbit > 0 && <>
              <div className="kpi-box"><div className="kpi" style={{fontSize: 18}}>{nic.speedMbit} Mb/s</div>
                <div className="kpi-label">NIC 대역폭 ({nic.iface})</div></div>
              <div className="kpi-box"><div className="kpi" style={{fontSize: 18}}>
                {((recResult.avgMBps * 8 / 1e6) / nic.speedMbit * 100).toFixed(0)}%</div>
                <div className="kpi-label">NIC 대비 평균 사용률</div></div>
            </>}
          </div>
          {recArm && !recArm.forced && recArm.gapBytes > 0 &&
            <p className="muted" style={{fontSize: 12, marginTop: 6}}>
              따라잡은 양: {humanBytes(recArm.gapBytes)} ({recArm.gapSeqno.toLocaleString()} seqno)</p>}
          {recResult.evidence && <p className="muted mono" style={{fontSize: 12, marginTop: 6}}>로그 근거: {recResult.evidence}</p>}

          <div className="row" style={{marginTop: 14}}>
            <div className="field grow"><label>결과 이름</label>
              <input value={saveName} onChange={e => setSaveName(e.target.value)} disabled={saved}/></div>
            <div className="field"><label>&nbsp;</label>
              <button onClick={saveResult} disabled={saved}>{saved ? '저장됨 ✓' : '결과 저장'}</button></div>
          </div>
          <div className="row" style={{marginTop: 6}}>
            {!recArm?.forced &&
              <button className="danger" disabled={busy} onClick={() => runSST(kill.victim)}
                title="같은 노드로 전체 SST 시간을 측정해 IST와 비교">이 노드로 SST 강제 측정</button>}
            <button className="secondary" onClick={reset}>초기화 (새 검사)</button>
            <span className="muted" style={{fontSize: 12, alignSelf: 'center'}}>※ 저장한 결과·차트는 <b>결과</b> 탭에서 확인</span>
          </div>
        </>
      )}
    </div>
  )
}

// --------------------------------------------------------------------------

function ResultsPanel({onErr}: {onErr: (s: string) => void}) {
  const [rows, setRows] = useState<Result[]>([])
  const load = async () => {
    try { setRows((await App.ListResults()) as unknown as Result[] || []) } catch (e: any) { onErr(String(e)) }
  }
  useEffect(() => { load() }, [])
  const del = async (id: string) => {
    if (!confirm('이 결과를 삭제할까요?')) return
    try { await App.DeleteResult(id); load() } catch (e: any) { onErr(String(e)) }
  }
  const isSST = (r: Result) => r.forced === 'sst' || r.method === 'SST'

  return (
    <>
      <div className="card">
        <div className="row" style={{justifyContent: 'space-between'}}>
          <h2 style={{margin: 0}}>복구시간 통계 — IST vs SST</h2>
          <button className="secondary" onClick={load}>새로고침</button>
        </div>
        <p className="muted" style={{fontSize: 12}}>
          x축 = 따라잡아야 할 데이터(IST는 gap, 클수록 오래 걸림) · y축 = Synced까지 시간. SST는 gap과 무관한 전체 스냅샷이라 <b>수평선</b>으로 표시됩니다. IST 선이 SST 선 위로 올라가는 지점이 <b>교차점</b>(그 이후엔 SST가 더 빠름).
        </p>
        <RecoveryChart rows={rows}/>
        <div className="row" style={{marginTop: 8}}>
          <span><span className="dot" style={{background: '#38a169'}}/> IST</span>
          <span><span className="dot" style={{background: '#e53e3e'}}/> SST (수평선)</span>
        </div>
      </div>

      <div className="card">
        <h2 style={{marginTop: 0}}>저장된 결과 ({rows.length})</h2>
        <table>
          <thead><tr>
            <th>이름</th><th>노드</th><th>방식</th>
            <th className="num">따라잡은 데이터</th><th className="num">받은 데이터</th>
            <th className="num">평균/피크 유입</th><th className="num">NIC</th><th className="num">시간(초)</th><th></th>
          </tr></thead>
          <tbody>
          {rows.map(r => (
            <tr key={r.id}>
              <td>{r.name}<div className="muted" style={{fontSize: 11}}>{r.profileName}</div></td>
              <td>{r.victim}</td>
              <td><span className={'badge ' + (isSST(r) ? 'sst' : r.method === 'IST' ? 'ist' : 'warn')}>{isSST(r) ? 'SST' : r.method}</span></td>
              <td className="num mono">{isSST(r) ? '전체' : humanBytes(r.gapBytes)}</td>
              <td className="num mono">{r.receivedBytes > 0 ? humanBytes(r.receivedBytes) : '—'}</td>
              <td className="num mono">{r.avgMBps > 0 ? `${humanBytes(r.avgMBps)}/s · ${humanBytes(r.peakMBps)}/s` : '—'}</td>
              <td className="num mono">{r.nicMbit > 0 ? `${r.nicMbit}Mb` : '—'}</td>
              <td className="num mono">{r.seconds.toFixed(1)}</td>
              <td><button className="danger" onClick={() => del(r.id)}>삭제</button></td>
            </tr>
          ))}
          {rows.length === 0 && <tr><td colSpan={9} className="muted">저장된 결과가 없습니다. 파괴검사에서 측정 후 저장하세요.</td></tr>}
          </tbody>
        </table>
      </div>
    </>
  )
}

function RecoveryChart({rows}: {rows: Result[]}): JSX.Element {
  const W = 660, H = 340, m = {l: 60, r: 20, t: 16, b: 44}
  const ist = rows.filter(r => !(r.forced === 'sst' || r.method === 'SST')).map(r => ({x: r.gapBytes, y: r.seconds, name: r.name}))
    .sort((a, b) => a.x - b.x)
  const sst = rows.filter(r => r.forced === 'sst' || r.method === 'SST').map(r => ({y: r.seconds, name: r.name}))

  if (ist.length === 0 && sst.length === 0)
    return <div className="muted" style={{padding: 20}}>데이터가 없습니다.</div>

  const xMax = Math.max(1, ...ist.map(p => p.x))
  const yMax = Math.max(1, ...ist.map(p => p.y), ...sst.map(p => p.y))
  const px = (x: number) => m.l + (x / xMax) * (W - m.l - m.r)
  const py = (y: number) => H - m.b - (y / yMax) * (H - m.t - m.b)

  const xticks = [0, xMax / 2, xMax]
  const yticks = [0, yMax / 2, yMax]

  return (
    <svg width="100%" viewBox={`0 0 ${W} ${H}`} style={{background: '#0f131c', borderRadius: 8}}>
      {/* axes */}
      <line x1={m.l} y1={H - m.b} x2={W - m.r} y2={H - m.b} stroke="#3a4150"/>
      <line x1={m.l} y1={m.t} x2={m.l} y2={H - m.b} stroke="#3a4150"/>
      {yticks.map((t, i) => (
        <g key={'y' + i}>
          <line x1={m.l} y1={py(t)} x2={W - m.r} y2={py(t)} stroke="#222a38"/>
          <text x={m.l - 8} y={py(t) + 4} textAnchor="end" fontSize="11" fill="#8a93a3">{t.toFixed(0)}s</text>
        </g>
      ))}
      {xticks.map((t, i) => (
        <text key={'x' + i} x={px(t)} y={H - m.b + 18} textAnchor="middle" fontSize="11" fill="#8a93a3">{humanBytes(t)}</text>
      ))}
      <text x={(m.l + W - m.r) / 2} y={H - 6} textAnchor="middle" fontSize="11" fill="#b8c2d4">따라잡을 데이터 (gap)</text>

      {/* SST horizontal lines */}
      {sst.map((s, i) => (
        <g key={'s' + i}>
          <line x1={m.l} y1={py(s.y)} x2={W - m.r} y2={py(s.y)} stroke="#e53e3e" strokeDasharray="6 4" strokeWidth="1.5"/>
          <text x={W - m.r - 4} y={py(s.y) - 5} textAnchor="end" fontSize="10" fill="#feb2b2">SST {s.y.toFixed(0)}s</text>
        </g>
      ))}

      {/* IST line + points */}
      {ist.length > 1 &&
        <polyline fill="none" stroke="#38a169" strokeWidth="2"
          points={ist.map(p => `${px(p.x)},${py(p.y)}`).join(' ')}/>}
      {ist.map((p, i) => (
        <g key={'i' + i}>
          <circle cx={px(p.x)} cy={py(p.y)} r="4" fill="#38a169"/>
          <text x={px(p.x)} y={py(p.y) - 8} textAnchor="middle" fontSize="9" fill="#9ae6b4">{p.y.toFixed(0)}s</text>
        </g>
      ))}
    </svg>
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
        <div className="field"><label>SSH 비밀번호</label>
          <input type="password" value={p.ssh.password || ''} onChange={e => set({ssh: {...p.ssh, password: e.target.value}})}/></div>
        <div className="field grow"><label>SSH 키 경로 (비밀번호 대신, 선택)</label>
          <input value={p.ssh.keyPath || ''} placeholder="키 인증 시에만 입력" onChange={e => set({ssh: {...p.ssh, keyPath: e.target.value}})}/></div>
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
