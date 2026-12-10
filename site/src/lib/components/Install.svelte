<script lang="ts">
	import { inview } from '$lib/actions/inview';
	import { INSTALL_OPTIONS } from '$lib/data';

	let copiedIdx = $state<number | null>(null);
	let timer: ReturnType<typeof setTimeout> | undefined;

	async function copy(cmd: string, i: number) {
		try {
			await navigator.clipboard.writeText(cmd);
		} catch {
			return; // clipboard blocked — the command is selectable text
		}
		copiedIdx = i;
		clearTimeout(timer);
		timer = setTimeout(() => (copiedIdx = null), 1600);
	}
</script>

<section class="section-block" id="install" aria-labelledby="install-h">
	<div class="shell" style="--pad-y: 72px">
		<div class="install reveal" use:inview>
			<h2 id="install-h">install.</h2>
			<div class="panel">
				<div class="panel-bar">pick one</div>
				<ul class="opts mono">
					{#each INSTALL_OPTIONS as o, i (o.label)}
						<li>
							<span class="label">{o.label}</span>
							<code>{o.cmd}</code>
							<button
								type="button"
								class="copy"
								onclick={() => copy(o.cmd, i)}
								aria-label="copy {o.label} command"
							>
								{copiedIdx === i ? 'copied' : 'copy'}
							</button>
						</li>
					{/each}
				</ul>
			</div>
		</div>
	</div>
</section>

<style>
	.install {
		position: relative;
		z-index: 1;
		max-width: 860px;
		margin: 0 auto;
	}

	h2 {
		font-size: clamp(1.5rem, 2.6vw, 1.9rem);
		font-weight: 540;
		letter-spacing: -0.02em;
		line-height: 1.2;
		margin-bottom: 20px;
	}

	.panel {
		border-radius: 8px;
		overflow: hidden;
	}

	.opts {
		list-style: none;
		padding: 6px 0;
		font-size: 12.5px;
	}

	li {
		display: grid;
		grid-template-columns: 110px 1fr auto;
		align-items: center;
		gap: 14px;
		padding: 8px 16px;
	}

	.label {
		color: var(--muted);
	}

	code {
		overflow-x: auto;
		white-space: nowrap;
		color: var(--ink);
	}

	.copy {
		font: inherit;
		font-size: 12px;
		color: var(--accent);
		background: none;
		border: 0;
		cursor: pointer;
		padding: 2px 6px;
	}

	.copy:hover {
		opacity: 0.75;
	}

	@media (max-width: 760px) {
		li {
			grid-template-columns: 1fr auto;
		}

		.label {
			grid-column: 1 / -1;
		}
	}
</style>
