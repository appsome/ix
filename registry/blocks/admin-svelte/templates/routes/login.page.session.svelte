<script lang="ts">
  import { page } from '$app/stores';
  import { login } from '$lib/ix/auth';

  // What /auth/login says in ?error= when the sign-in did not work.
  const messages: Record<string, string> = {
    state: 'The sign-in took too long, or ended in another browser. Please try again.',
    provider: 'The sign-in service cannot be reached. Please try again later.',
    denied: 'You may not sign in here.'
  };

  $: error = $page.url.searchParams.get('error');
  $: returnTo = $page.url.searchParams.get('return_to') ?? '/';
</script>

<div class="flex min-h-screen items-center justify-center bg-slate-50">
  <div class="w-80 rounded-lg border bg-white p-6 shadow-sm">
    <h1 class="mb-4 text-lg font-semibold">Sign in</h1>
    {#if error}
      <p class="mb-3 rounded bg-red-50 px-3 py-2 text-sm text-red-700">
        {messages[error] ?? 'The sign-in did not work. Please try again.'}
      </p>
    {/if}
    <button
      class="w-full rounded bg-slate-900 px-3 py-2 text-sm text-white"
      on:click={() => login(returnTo)}
    >
      Sign in
    </button>
  </div>
</div>
