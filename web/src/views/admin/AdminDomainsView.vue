<script setup lang="ts">
import { api, call, messageOf, type SignupDomain } from '@/api/client'
import { formatDate } from '@/lib/format'
import { session } from '@/session'
import { computed, onMounted, ref } from 'vue'

// The mailbox domains that may sign up by themselves (docs/design.md, 6.1),
// with their accounts, and other domains that have accounts.

const domains = ref<SignupDomain[]>([])
const source = ref<'managed' | 'config' | 'any'>()
const loading = ref(true)
const error = ref('')
const notice = ref('')
const input = ref('')
const busy = ref(false)
const confirming = ref<string | null>(null) // the domain whose removal awaits a second click

const managed = computed(() => source.value === 'managed')
const inviteMode = computed(() => session.site?.registration_mode === 'invite')
const listed = computed(() => domains.value.filter(d => d.listed))
const others = computed(() => domains.value.filter(d => !d.listed))

async function load() {
  loading.value = true
  error.value = ''
  try {
    const r = await call(api.GET('/api/v1/admin/signup-domains'))
    source.value = r.source
    domains.value = r.items
  } catch (e) {
    error.value = messageOf(e)
  } finally {
    loading.value = false
  }
}
onMounted(load)

/** change makes one change to the list and shows the result. */
async function change(request: () => Promise<string>) {
  busy.value = true
  error.value = ''
  notice.value = ''
  try {
    const done = await request()
    confirming.value = null
    await load()
    notice.value = done
  } catch (e) {
    error.value = messageOf(e)
  } finally {
    busy.value = false
  }
}

function add(domain: string) {
  return change(async () => {
    const d = await call(api.POST('/api/v1/admin/signup-domains', { body: { domain } }))
    return `已把 ${d.domain} 加入名单，立即生效。`
  })
}

async function submit() {
  await add(input.value.trim())
  if (!error.value) input.value = ''
}

function remove(d: SignupDomain) {
  if (confirming.value !== d.domain) {
    confirming.value = d.domain
    return
  }
  void change(async () => {
    await call(api.DELETE('/api/v1/admin/signup-domains/{domain}', { params: { path: { domain: d.domain } } }))
    return `已移除 ${d.domain}，已有账户不受影响。`
  })
}
</script>

<template>
  <header class="zg-pagehead"><div><h1 class="zg-pagehead__title">注册域名</h1>
    <div class="zg-pagehead__meta">哪些域名的邮箱可以自行注册，以及各域名的账户数</div></div>
  </header>
  <p v-if="source === 'config'" class="notice notice-info">名单由服务器配置 SIGNUP_EMAIL_DOMAINS 决定，这里只能查看。清空这一项并重启服务后，可以在这里增删。</p>
  <p v-else-if="source === 'any'" class="notice notice-info">服务器配置 SIGNUP_EMAIL_DOMAINS 设为不限域名。清空这一项并重启服务后，可以在这里管理名单。</p>
  <p v-if="inviteMode" class="notice notice-info">现在是邀请制，不能自行注册，名单只限制普通用户能邀请哪些邮箱。</p>
  <form v-if="managed" class="zg-shard zg-panel domain-form" @submit.prevent="submit">
    <label class="zg-field"><span class="zg-field__label">添加域名</span>
      <span class="zg-shard zg-input zg-input--text"><input v-model="input" placeholder="example.com" maxlength="254" autocapitalize="none" autocomplete="off" spellcheck="false" required></span>
      <span class="zg-field__hint">域名精确匹配，子域名要单独添加。不要加入一次性邮箱，或任何人都能随意开设邮箱的域名。</span></label>
    <div class="row"><button class="zg-shard zg-btn zg-btn--sm" type="submit" :disabled="busy || !input.trim()">加入名单</button></div>
  </form>
  <p v-if="notice" class="notice notice-ok" role="status">{{ notice }}</p>
  <p v-if="error" class="notice notice-danger" role="alert">{{ error }} <button class="btn-link" @click="load">刷新列表</button></p>
  <p v-if="loading && !source" class="muted" role="status">加载中…</p>

  <section v-if="managed || source === 'config'" aria-labelledby="listed-title">
    <h2 id="listed-title" class="zg-panel__title domain-title">名单（{{ listed.length }}）</h2>
    <p class="muted small">移除域名只阻止新注册和普通用户的新邀请。已有账户、管理员的邀请和公共邀请链接不受影响。</p>
    <div class="zg-shard zg-tablewrap"><div class="zg-tablewrap__scroll"><table class="zg-table">
      <thead><tr><th>域名</th><th class="is-num">已注册</th><template v-if="managed"><th>添加</th><th>操作</th></template></tr></thead>
      <tbody>
        <tr v-for="d in listed" :key="d.domain">
          <td class="is-mono name">{{ d.domain }}</td>
          <td class="is-num"><RouterLink v-if="d.registered || d.pending" class="btn-link" :to="{ path: '/admin/users', query: { domain: d.domain } }">{{ d.registered }}</RouterLink><template v-else>0</template>
            <span v-if="d.pending" class="zg-table__sub">未登录 {{ d.pending }}</span></td>
          <template v-if="managed">
            <td>{{ d.added_by ? formatDate(d.added_at) : '—' }}<span v-if="d.added_by" class="zg-table__sub">{{ d.added_by }}</span></td>
            <td><button class="btn-link danger" :aria-label="`${confirming === d.domain ? '确认移除' : '移除'} ${d.domain}`" :disabled="busy" @click="remove(d)">{{ confirming === d.domain ? '确认移除' : '移除' }}</button></td>
          </template>
        </tr>
        <tr v-if="!listed.length"><td colspan="4">名单是空的，没有邮箱可以自行注册。</td></tr>
      </tbody>
    </table></div></div>
  </section>

  <section v-if="others.length" aria-labelledby="others-title">
    <h2 id="others-title" class="zg-panel__title domain-title">{{ source === 'any' ? '已有账户的域名' : '名单外的域名' }}（{{ others.length }}）</h2>
    <p v-if="source !== 'any'" class="muted small">这些域名不在名单里，但已有账户，例如通过邀请注册的。</p>
    <div class="zg-shard zg-tablewrap"><div class="zg-tablewrap__scroll"><table class="zg-table">
      <thead><tr><th>域名</th><th class="is-num">已注册</th><th v-if="managed">操作</th></tr></thead>
      <tbody>
        <tr v-for="d in others" :key="d.domain">
          <td class="is-mono name">{{ d.domain }}</td>
          <td class="is-num"><RouterLink class="btn-link" :to="{ path: '/admin/users', query: { domain: d.domain } }">{{ d.registered }}</RouterLink>
            <span v-if="d.pending" class="zg-table__sub">未登录 {{ d.pending }}</span></td>
          <td v-if="managed"><button class="btn-link" :aria-label="`把 ${d.domain} 加入名单`" :disabled="busy" @click="add(d.domain)">加入名单</button></td>
        </tr>
      </tbody>
    </table></div></div>
  </section>
</template>

<style scoped>
.domain-form { max-width: 560px; margin-bottom: var(--space-4); }
.domain-title { margin: var(--space-6) 0 var(--space-3); }
/* A long domain wraps, so the count and the button stay on a phone's screen. */
.zg-table th, .zg-table td { white-space: nowrap; }
.zg-table .name { white-space: normal; overflow-wrap: anywhere; min-width: 9em; }
.danger { color: var(--danger); }
</style>
