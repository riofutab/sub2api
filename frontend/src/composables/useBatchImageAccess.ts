import { computed, ref } from 'vue'
import { keysAPI } from '@/api/keys'
import { useAuthStore } from '@/stores/auth'
import type { ApiKey } from '@/types'

const loaded = ref(false)
const loading = ref(false)
const hasAllowedBatchImageKey = ref(false)
let pendingLoad: Promise<boolean> | null = null
const loadedSessionKey = ref<string | null>(null)
let requestGeneration = 0
const pageSize = 100

function getAuthSessionKey(authStore: ReturnType<typeof useAuthStore>): string {
  // Token rotation keeps the session, a new login by the same user does not.
  return [authStore.user?.id, authStore.sessionVersion].join('/')
}

function keyAllowsBatchImage(key: ApiKey): boolean {
  return (
    key.status === 'active' &&
    key.group?.platform === 'gemini' &&
    key.group?.allow_batch_image_generation === true
  )
}

async function loadBatchImageAccess(force = false): Promise<boolean> {
  const authStore = useAuthStore()
  if (!authStore.isAuthenticated) {
    requestGeneration += 1
    loaded.value = false
    loadedSessionKey.value = null
    hasAllowedBatchImageKey.value = false
    loading.value = false
    pendingLoad = null
    return false
  }

  const sessionKey = getAuthSessionKey(authStore)
  if (loadedSessionKey.value !== sessionKey) {
    requestGeneration += 1
    loaded.value = false
    hasAllowedBatchImageKey.value = false
    pendingLoad = null
    loadedSessionKey.value = sessionKey
  }

  if (loaded.value && !force) {
    return hasAllowedBatchImageKey.value
  }

  if (pendingLoad && !force) {
    return pendingLoad
  }

  const generation = ++requestGeneration
  loading.value = true
  const request = (async () => {
    let page = 1
    while (true) {
      const response = await keysAPI.list(page, pageSize, {
        status: 'active',
        sort_by: 'created_at',
        sort_order: 'desc'
      })

      if (generation !== requestGeneration || !authStore.isAuthenticated || getAuthSessionKey(authStore) !== sessionKey) {
        return false
      }

      if ((response.items || []).some(keyAllowsBatchImage)) {
        hasAllowedBatchImageKey.value = true
        loaded.value = true
        return true
      }

      if (page >= response.pages || (response.items || []).length === 0) {
        hasAllowedBatchImageKey.value = false
        loaded.value = true
        return false
      }

      page += 1
    }
  })()
    .catch(() => {
      if (generation === requestGeneration) {
        hasAllowedBatchImageKey.value = false
        loaded.value = false
      }
      return false
    })
    .finally(() => {
      if (generation === requestGeneration) {
        loading.value = false
        pendingLoad = null
      }
    })

  pendingLoad = request
  return request
}

export function useBatchImageAccess() {
  const auth = useAuthStore()
  const current = computed(() => loadedSessionKey.value === getAuthSessionKey(auth) && auth.isAuthenticated)
  const canUseBatchImage = computed(() => current.value && hasAllowedBatchImageKey.value)

  return {
    canUseBatchImage,
    batchImageAccessLoaded: computed(() => current.value && loaded.value),
    batchImageAccessLoading: computed(() => current.value && loading.value),
    refreshBatchImageAccess: loadBatchImageAccess,
  }
}
