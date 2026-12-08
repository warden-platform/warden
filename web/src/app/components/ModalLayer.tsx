import { useEffect, useRef, type ReactNode } from 'react'
import { createPortal } from 'react-dom'

const FOCUSABLE =
  'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])'

/**
 * Shared modal chrome: scrim + Escape-to-close + focus containment.
 *
 * Rendered through a portal into <body> on purpose. A modal-layer nested in a
 * positioned ancestor inherits that ancestor's stacking context, so its
 * z-index stops competing at the page level — a dialog mounted inside the
 * sticky topbar (z-20) ended up *below* the fixed sidebar (z-30), leaving the
 * sidebar clickable and the scrim unreachable. Portalling keeps every dialog
 * above the whole shell.
 */
export function ModalLayer({ onClose, label, children }: { onClose: () => void; label: string; children: ReactNode }) {
  const layerRef = useRef<HTMLDivElement>(null)
  // Latest-ref pattern: callers commonly pass inline arrow functions, and
  // rebinding the key handler on every render would drop a keypress that
  // lands between the remove and the add.
  const onCloseRef = useRef(onClose)
  useEffect(() => {
    onCloseRef.current = onClose
  })

  useEffect(() => {
    const layer = layerRef.current
    if (!layer) return
    // aria-modal promises the dialog owns focus: move it inside on open.
    const initial = [...layer.querySelectorAll<HTMLElement>(FOCUSABLE)].find((el) => !el.classList.contains('modal-scrim'))
    initial?.focus()
  }, [])

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        onCloseRef.current()
        return
      }
      if (event.key !== 'Tab') return
      const layer = layerRef.current
      if (!layer) return
      const focusables = [...layer.querySelectorAll<HTMLElement>(FOCUSABLE)].filter((el) => !el.classList.contains('modal-scrim'))
      if (!focusables.length) return
      const first = focusables[0]
      const last = focusables[focusables.length - 1]
      const active = document.activeElement
      // Keep Tab inside the dialog; also pull focus back in if it escaped.
      if (event.shiftKey && (active === first || !layer.contains(active))) {
        event.preventDefault()
        last.focus()
      } else if (!event.shiftKey && (active === last || !layer.contains(active))) {
        event.preventDefault()
        first.focus()
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [])

  return createPortal(
    <div className="modal-layer" role="presentation" ref={layerRef}>
      <button className="modal-scrim" aria-label={label} onClick={onClose} />
      {children}
    </div>,
    document.body,
  )
}
