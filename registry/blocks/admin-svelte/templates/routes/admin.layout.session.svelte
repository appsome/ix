<script lang="ts">
  import { logout } from '$lib/ix/auth';
  import type { LayoutData } from './$types';

  export let data: LayoutData;

  $: who = data.session.data.name || data.session.data.email || data.session.subject;
</script>

<div class="flex min-h-screen">
  <aside class="w-56 shrink-0 border-r bg-slate-50 p-4">
    <h1 class="mb-4 text-lg font-semibold">Admin</h1>
    <nav class="flex flex-col gap-1 text-sm">
      <a class="rounded px-2 py-1 hover:bg-slate-200" href="/">Dashboard</a>
      <!-- Per-entity links land here as you run `ix add entity --frontend`. -->
    </nav>

    <div class="mt-6 border-t pt-4">
      <!-- An org switcher of your application goes here. -->
      <p class="truncate text-sm text-slate-600" title={data.session.subject}>{who}</p>
      <button class="mt-3 text-sm text-red-600 hover:underline" on:click={logout}>Sign out</button>
    </div>
  </aside>

  <main class="flex-1 p-6">
    <slot />
  </main>
</div>
