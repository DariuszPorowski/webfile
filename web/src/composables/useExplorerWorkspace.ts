import { inject, onBeforeUnmount, ref, shallowReactive, shallowRef, type InjectionKey, type Ref } from 'vue'
import { api } from '@/api/client'
import type { FileEntry } from '@/types/files'
import { createThumbnailJobs } from '@/composables/useThumbnailJobs'
import type { UserPreferences } from '@/preferences'

export type PaneId = 'left' | 'right'
export type TransferMode = 'copy' | 'move'
export const fileDragType = 'application/x-webfile-items'
export type PaneController = {
  path: Ref<string>
  canHide: () => boolean
  focus: () => void
  snapshot: () => { path: string; entries: FileEntry[]; singleRootPath: string } | null
}

export function createExplorerWorkspace() {
  const preferences = shallowRef<UserPreferences | null>(null)
  const thumbnails = createThumbnailJobs()
  let preferenceWrites: Promise<unknown> = Promise.resolve()
  // A few files transfer at once so small-file batches are not bound by one
  // round trip per file. Three leaves HTTP/1.1 connections for browsing.
  const uploadConcurrency = 3
  let activeUploads = 0
  const waitingUploads: Array<() => void> = []
  let disposed = false
  onBeforeUnmount(() => { disposed = true; api.abandonUploads() })
  return {
    split: ref(false),
    activePane: ref<PaneId>('left'),
    panes: shallowReactive(new Map<PaneId, PaneController>()),
    clipboard: ref<{ mode: TransferMode; paths: string[] } | null>(null),
    drag: shallowRef<{ token: string; entries: FileEntry[] } | null>(null),
    operationsVisible: ref(false),
    settingsVisible: ref(false),
    taskAttention: ref(false),
    thumbnailJobs: thumbnails.jobs,
    thumbnails,
    preferences,
    // Upload operation IDs whose completion is reported by their batch summary.
    quietUploads: new Map<string, { completed: number }>(),
    enqueueUpload(run: () => Promise<void>) {
      return new Promise<void>((resolve, reject) => {
        const start = () => {
          if (disposed) { resolve(); waitingUploads.shift()?.(); return }
          activeUploads++
          Promise.resolve().then(run).then(resolve, reject).finally(() => {
            activeUploads--
            waitingUploads.shift()?.()
          })
        }
        if (activeUploads < uploadConcurrency) start()
        else waitingUploads.push(start)
      })
    },
    savePreferences(snapshot: UserPreferences) {
      preferences.value = { ...snapshot }
      const write = preferenceWrites.catch(() => undefined).then(() => {
        if (disposed) throw new Error('Workspace is closed')
        return api.savePreferences(snapshot)
      })
      preferenceWrites = write
      return write
    },
    toggleSplit: () => {},
  }
}

export const explorerWorkspaceKey: InjectionKey<ReturnType<typeof createExplorerWorkspace>> = Symbol('explorer-workspace')
export function useExplorerWorkspace() { return inject(explorerWorkspaceKey)! }

export function dropMode(event: Pick<DragEvent, 'ctrlKey' | 'shiftKey'>): TransferMode {
  return event.ctrlKey && !event.shiftKey ? 'copy' : 'move'
}

export function acceptsFileDrop(event: DragEvent) {
  return [...(event.dataTransfer?.types ?? [])].some(type => type === 'Files' || type === fileDragType)
}
