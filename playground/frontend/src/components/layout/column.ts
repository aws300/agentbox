import { tw } from '@/lib/cn';

/**
 * The column every page stands in: `Shell`'s root, and the launch's column in `Document.tsx`, from
 * this one string, so the launch draws the page's boxes and the hand-over moves nothing.
 *
 *     <div data-stage class={SHELL_COLUMN}>…</div>
 *
 * The full window's height, capped at 100rem and centred, with the template's trailing gutters on
 * both sides (12px on a phone, 16 from `md`, 24 from `lg`) and the safe area at the top. `tw`,
 * because a class string held in a constant is renamed by the build only when tagged.
 */
export const SHELL_COLUMN = tw`mx-auto flex min-h-dvh w-full max-w-[100rem] flex-col px-3 pt-[env(safe-area-inset-top)] md:px-4 lg:px-6`;
