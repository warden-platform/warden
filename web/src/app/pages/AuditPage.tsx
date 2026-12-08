import { useRef, useState } from 'react'
import { ChevronDown, Fingerprint, ListFilter, Loader2, Search, SlidersHorizontal } from 'lucide-react'
import { listAuditEvents, type ApiAuditEvent } from '../../shared/api'
import { Badge } from '../components/Badge'
import { EmptyState, ErrorState, LoadingState } from '../components/States'
import { apiAuditToView } from '../lib/mappers'
import { useApiQuery } from '../lib/useApiQuery'

const CATEGORIES = ['全部', '执行', '审批', '授权', '连接器', '策略', '权限', '系统'] as const
const CATEGORY_QUERY: Record<string, string> = {
  执行: 'execution',
  审批: 'access_request',
  授权: 'grant',
  连接器: 'connector',
  策略: 'policy',
  权限: 'permission_drift',
  系统: 'system',
}

// The audit trail is append-only and unbounded, so the page walks it with
// offset paging instead of showing only the newest window.
const PAGE_SIZE = 200

export function AuditPage() {
  const [query, setQuery] = useState('')
  const [category, setCategory] = useState<string>('全部')
  const [workspaceId, setWorkspaceId] = useState('')
  const [agentId, setAgentId] = useState('')
  const [taskId, setTaskId] = useState('')
  const [delegationTokenId, setDelegationTokenId] = useState('')
  const [advancedOpen, setAdvancedOpen] = useState(false)
  const [extraEvents, setExtraEvents] = useState<ApiAuditEvent[]>([])
  const [loadingMore, setLoadingMore] = useState(false)
  const [moreError, setMoreError] = useState('')
  const [hasMore, setHasMore] = useState(false)
  // Bumped whenever the first page is (re)loaded; a "load more" response that
  // started before that must not be appended to the new result set.
  const generation = useRef(0)

  const filters = {
    q: query.trim(),
    category: CATEGORY_QUERY[category],
    workspaceId: workspaceId.trim(),
    agentId: agentId.trim(),
    taskId: taskId.trim(),
    delegationTokenId: delegationTokenId.trim(),
  }

  const eventsQuery = useApiQuery(
    () => listAuditEvents(filters, PAGE_SIZE, 0),
    [query, category, workspaceId, agentId, taskId, delegationTokenId],
    {
      debounceMs: 300,
      onSuccess: (rows) => {
        generation.current += 1
        setExtraEvents([])
        setMoreError('')
        setHasMore(rows.length === PAGE_SIZE)
      },
    },
  )
  const firstPage = eventsQuery.data ?? []
  const events = extraEvents.length ? [...firstPage, ...extraEvents] : firstPage
  const loading = eventsQuery.loading
  const error = eventsQuery.error
  const load = () => eventsQuery.reload()

  const loadMore = () => {
    if (loadingMore || !hasMore) return
    const startedAt = generation.current
    setLoadingMore(true)
    setMoreError('')
    listAuditEvents(filters, PAGE_SIZE, events.length)
      .then((rows) => {
        if (generation.current !== startedAt) return
        setExtraEvents((prev) => [...prev, ...rows])
        setHasMore(rows.length === PAGE_SIZE)
      })
      .catch((e: Error) => {
        if (generation.current !== startedAt) return
        setMoreError(e.message || '加载更多失败')
      })
      .finally(() => {
        if (generation.current !== startedAt) return
        setLoadingMore(false)
      })
  }

  if (loading) return <LoadingState />
  if (error) return <ErrorState message={error} onRetry={() => load()} />

  const view = events.map(apiAuditToView)
  const list = view

  return (
    <section className="panel">
      <div className="ops-ph">
        <span>Audit Trail · 不可变审计时间线</span>
        <span className="font-mono text-[10px] text-content-subtle dark:text-content-dark-subtle">
          {hasMore ? `已加载 ${list.length} 条` : `${list.length} 条事件`}
        </span>
      </div>
      <div className="toolbar">
        <div className="search-box">
          <Search size={17} />
          <input
            aria-label="搜索审计事件"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="搜索事件、主体或 Trace ID"
          />
        </div>
        <div className="toolbar-actions">
          <label className="select-wrap">
            <span className="sr-only">分类</span>
            <select value={category} onChange={(e) => setCategory(e.target.value)}>
              {CATEGORIES.map((c) => (
                <option key={c}>{c}</option>
              ))}
            </select>
            <ChevronDown size={15} />
          </label>
          <button className={`quiet-button ${advancedOpen ? 'selected' : ''}`} onClick={() => setAdvancedOpen((current) => !current)}>
            <SlidersHorizontal size={16} />
            外部上下文
          </button>
          <button className="quiet-button" onClick={() => load()}>
            <ListFilter size={16} />
            刷新
          </button>
        </div>
      </div>
      {advancedOpen && (
        <div className="audit-filter-panel">
          <label>
            <span>Workspace ID</span>
            <input value={workspaceId} onChange={(e) => setWorkspaceId(e.target.value)} placeholder="workspace-prod" />
          </label>
          <label>
            <span>Agent ID</span>
            <input value={agentId} onChange={(e) => setAgentId(e.target.value)} placeholder="agent-release-01" />
          </label>
          <label>
            <span>Task ID</span>
            <input value={taskId} onChange={(e) => setTaskId(e.target.value)} placeholder="task-4821" />
          </label>
          <label>
            <span>Delegation Token ID</span>
            <input value={delegationTokenId} onChange={(e) => setDelegationTokenId(e.target.value)} placeholder="UUID" />
          </label>
          <button
            className="quiet-button"
            onClick={() => {
              setWorkspaceId('')
              setAgentId('')
              setTaskId('')
              setDelegationTokenId('')
            }}
          >
            清空
          </button>
        </div>
      )}
      {list.length === 0 ? (
        <EmptyState icon={Fingerprint} title="没有审计事件" text="受控动作的决策、授权和执行事件会在这里按时间倒序展示。" />
      ) : (
        <div className="audit-list">
          {list.map((item) => (
            <div className="audit-item" key={item.id}>
              <div className={`audit-dot audit-${item.result}`} />
              <span className="audit-time">{item.time}</span>
              <Badge
                tone={
                  item.result === '拒绝'
                    ? 'danger'
                    : item.result === '允许' || item.result === '完成'
                      ? 'success'
                      : item.result === '待处理'
                        ? 'warning'
                        : 'neutral'
                }
              >
                {item.category}
              </Badge>
              <div className="audit-copy">
                <strong>{item.event}</strong>
                <span>
                  {item.actor}
                  {(() => {
                    const context = (events.find((event) => event.id === item.id)?.metadata?.external_context ?? {}) as Record<
                      string,
                      unknown
                    >
                    const workspace = typeof context.workspaceId === 'string' ? context.workspaceId : ''
                    const task = typeof context.taskId === 'string' ? context.taskId : ''
                    return workspace || task ? ` · ${workspace}${task ? ` / ${task}` : ''}` : ''
                  })()}
                </span>
              </div>
              <code title={item.traceId}>{item.traceId}</code>
            </div>
          ))}
        </div>
      )}
      {(hasMore || moreError) && (
        <div className="mt-4 flex flex-col items-center gap-2">
          {moreError && <p className="text-xs text-content-subtle">{moreError}</p>}
          {hasMore && (
            <button className="quiet-button" onClick={loadMore} disabled={loadingMore}>
              {loadingMore && <Loader2 size={15} className="spin" />}
              {loadingMore ? '正在加载' : `加载更早的 ${PAGE_SIZE} 条`}
            </button>
          )}
        </div>
      )}
    </section>
  )
}
