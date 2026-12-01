import { useEffect, useState } from 'react'
import { Plus, Trash2 } from 'lucide-react'
import { toast } from 'sonner'

import api from '@/api/client'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { ShelfPicker, WarehousePicker } from './BillDetail/components/WarehousePicker'

interface WarehouseShelf {
  wh_code: string
  shelf_code: string
}

interface WarehouseDefaults {
  warehouse_shelves: WarehouseShelf[]
}

const settingsPath = '/api/settings/product-warehouse-defaults'
const maxPairs = 50
const emptyPair = { wh_code: '', shelf_code: '' }
const pairKey = (pair: WarehouseShelf) => JSON.stringify([pair.wh_code, pair.shelf_code])

function errorMessage(error: unknown, fallback: string) {
  const response = (error as { response?: { data?: { error?: unknown } } })?.response
  return typeof response?.data?.error === 'string' ? response.data.error : fallback
}

export function ProductWarehouseDefaults({ pendingRestart }: { pendingRestart: boolean }) {
  const [saved, setSaved] = useState<WarehouseShelf[] | null>(null)
  const [pairs, setPairs] = useState<WarehouseShelf[]>([])
  const [draft, setDraft] = useState<WarehouseShelf>(emptyPair)
  const [saving, setSaving] = useState(false)
  const [loadAttempt, setLoadAttempt] = useState(0)
  const [loadError, setLoadError] = useState('')
  const [saveError, setSaveError] = useState('')

  useEffect(() => {
    const controller = new AbortController()
    setLoadError('')
    api.get<WarehouseDefaults>(settingsPath, { signal: controller.signal })
      .then(({ data }) => {
        setSaved(data.warehouse_shelves)
        setPairs(data.warehouse_shelves)
      })
      .catch((error: unknown) => {
        if (!controller.signal.aborted) {
          setLoadError(errorMessage(error, 'โหลดค่าเริ่มต้นคลังสินค้าไม่ได้'))
        }
      })
    return () => controller.abort()
  }, [loadAttempt])

  const duplicate = pairs.some((pair) => pairKey(pair) === pairKey(draft))
  const dirty = saved !== null &&
    (saved.length !== pairs.length || saved.some((pair, index) => pairKey(pair) !== pairKey(pairs[index])))
  const draftStarted = !!draft.wh_code
  const canEdit = !saving && !pendingRestart

  const addPair = () => {
    if (!canEdit || !draft.wh_code || !draft.shelf_code || duplicate || pairs.length >= maxPairs) return
    setPairs([...pairs, draft])
    setDraft(emptyPair)
    setSaveError('')
  }

  const save = async () => {
    if (!canEdit || !dirty || draftStarted) return
    setSaving(true)
    setSaveError('')
    try {
      const { data } = await api.put<WarehouseDefaults>(settingsPath, { warehouse_shelves: pairs })
      setSaved(data.warehouse_shelves)
      setPairs(data.warehouse_shelves)
      toast.success('บันทึกค่าเริ่มต้นคลังของสินค้าใหม่แล้ว')
    } catch (error) {
      setSaveError(errorMessage(error, 'บันทึกค่าเริ่มต้นคลังสินค้าไม่ได้ กรุณาลองอีกครั้ง'))
    } finally {
      setSaving(false)
    }
  }

  return (
    <Card className="space-y-4 p-4" aria-labelledby="product-warehouse-defaults-heading">
      <div className="space-y-1">
        <h2 className="text-base font-semibold" id="product-warehouse-defaults-heading">
          คลังและพื้นที่เก็บของสินค้าใหม่
        </h2>
        <p className="text-sm text-muted-foreground">
          BillFlow จะเพิ่มทุกคู่ที่บันทึกไว้ใน SML เมื่อสร้างรหัสสินค้าใหม่จากหน้าบิล
        </p>
      </div>

      {saved === null ? (
        loadError ? (
          <div className="flex flex-wrap items-center gap-2 text-sm">
            <p role="alert" className="text-destructive">{loadError}</p>
            <Button type="button" variant="outline" size="sm" onClick={() => setLoadAttempt((attempt) => attempt + 1)}>
              ลองใหม่
            </Button>
          </div>
        ) : (
          <p role="status" className="text-sm text-muted-foreground">กำลังโหลดค่าเริ่มต้นคลังสินค้า…</p>
        )
      ) : (
        <>
          {pairs.length > 0 ? (
            <ul className="flex flex-wrap gap-2" aria-label="คู่คลังและพื้นที่เก็บที่เลือก">
              {pairs.map((pair) => (
                <li key={pairKey(pair)} className="flex items-center gap-1 rounded-md border bg-muted/35 pl-2.5">
                  <span className="text-sm"><bdi>{pair.wh_code}</bdi> / <bdi>{pair.shelf_code}</bdi></span>
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon"
                    className="size-8 text-muted-foreground hover:text-destructive"
                    aria-label={`ลบคู่ ${pair.wh_code} / ${pair.shelf_code}`}
                    disabled={!canEdit}
                    onClick={() => {
                      setPairs(pairs.filter((current) => pairKey(current) !== pairKey(pair)))
                      setSaveError('')
                    }}
                  >
                    <Trash2 aria-hidden="true" />
                  </Button>
                </li>
              ))}
            </ul>
          ) : (
            <p className="text-sm text-muted-foreground">ยังไม่ได้ตั้งคู่คลังและพื้นที่เก็บสำหรับสินค้าใหม่</p>
          )}

          {pairs.length < maxPairs ? (
            <div className="grid max-w-2xl items-end gap-2 sm:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_auto]">
              <div className="min-w-0 space-y-1" role="group" aria-labelledby="product-default-warehouse-label">
                <p id="product-default-warehouse-label" className="text-sm font-medium">คลัง</p>
                <WarehousePicker value={draft.wh_code} disabled={!canEdit} onChange={({ code }) =>
                  setDraft((pair) => code === pair.wh_code ? pair : { wh_code: code, shelf_code: '' })
                } />
              </div>
              <div className="min-w-0 space-y-1" role="group" aria-labelledby="product-default-shelf-label">
                <p id="product-default-shelf-label" className="text-sm font-medium">พื้นที่เก็บ</p>
                <ShelfPicker key={draft.wh_code} warehouseCode={draft.wh_code} value={draft.shelf_code}
                  disabled={!canEdit} onChange={({ code }) => setDraft((pair) => ({ ...pair, shelf_code: code }))} />
              </div>
              <Button type="button" variant="outline" disabled={!canEdit || !draft.wh_code || !draft.shelf_code || duplicate} onClick={addPair}>
                <Plus aria-hidden="true" />
                เพิ่มคู่นี้
              </Button>
            </div>
          ) : (
            <p className="text-sm text-muted-foreground">เลือกได้สูงสุด {maxPairs} คู่</p>
          )}
          {draftStarted && (
            <div className="flex flex-wrap items-center gap-x-2 text-xs text-muted-foreground">
              <p role="status">{duplicate ? 'เลือกคู่นี้ไว้แล้ว' : 'เลือกพื้นที่เก็บแล้วกดเพิ่มคู่นี้ก่อนบันทึก'}</p>
              <Button type="button" variant="ghost" size="sm" className="h-7 px-2 text-xs"
                disabled={!canEdit} onClick={() => setDraft(emptyPair)}>
                ล้างคู่ที่กำลังเลือก
              </Button>
            </div>
          )}
          {saveError && <p role="alert" className="text-sm text-destructive">{saveError}</p>}
          <div className="flex flex-wrap items-center justify-between gap-3 border-t pt-3">
            <p className="text-xs text-muted-foreground">
              {pendingRestart
                ? 'รีสตาร์ทเพื่อใช้ค่าการเชื่อมต่อ SML ล่าสุดก่อนตั้งค่า'
                : 'เมื่อเพิ่มคลังหรือพื้นที่เก็บใน SML ให้กดรีเฟรชในตัวเลือกคลัง'}
            </p>
            <Button type="button" size="sm" disabled={!canEdit || !dirty || draftStarted} onClick={() => void save()}>
              {saving ? 'กำลังบันทึก…' : 'บันทึกค่าเริ่มต้นคลัง'}
            </Button>
          </div>
        </>
      )}
    </Card>
  )
}
