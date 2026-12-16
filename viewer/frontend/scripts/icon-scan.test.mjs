// @vitest-environment node
/**
 * What `icon-scan.mjs` takes for an icon name, and what it does not.
 *
 * The words used as bait below (`note`, `details`, `draft`, `domain`, `pages`, `token`, `title`,
 * `label`) are all real Material Symbols names: a scan that took any quoted word would cut each
 * into the font and fail the next build.
 *
 * This file is itself proof of one rule: it is full of quoted glyph names, and because it is a
 * test file the scan of the app never reads it.
 */
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { afterAll, describe, expect, it } from 'vitest';
import { iconNamesInJson, iconNamesInSource, scanIcons, scannedFiles } from './icon-scan.mjs';

const tsx = (text) => iconNamesInSource('fixture.tsx', text);
const ts = (text) => iconNamesInSource('fixture.ts', text);

describe('real usages are found', () => {
  it('the Icon component and icon props, literal or conditional', () => {
    expect(
      tsx(`
        const a = <Icon name="search" />;
        const b = <Icon name={open() ? 'expand_less' : 'expand_more'} size="sm" />;
        const c = <Button icon="add" variant="primary">New</Button>;
        const d = <DataTable emptyIcon={props.emptyIcon ?? 'inbox'} />;
        const e = <span data-icon={\`bolt\`} />;
        const f = <MenuRow trailing={active() ? 'check' : undefined} label="Row" />;
        const g = <ui.Icon name="home" />;
      `),
    ).toEqual(['add', 'bolt', 'check', 'expand_less', 'expand_more', 'home', 'inbox', 'search']);
  });

  it('icon fields in data: navigation lists, nested lists, conditional values', () => {
    expect(
      ts(`
        export const nav = [
          { id: 'home', label: 'Home', icon: 'dashboard' },
          { id: 'more', label: 'More', icon: wide ? 'left_panel_open' : 'menu', children: [{ id: 'x', icon: 'tune' }] },
        ];
        export const picker = { icons: ['palette', 'widgets'] };
      `),
    ).toEqual(['dashboard', 'left_panel_open', 'menu', 'palette', 'tune', 'widgets']);
  });

  it('lookup maps, lists and functions named for an icon', () => {
    expect(
      ts(`
        const variantIcon: Record<string, string> = { default: 'info', error: 'error' };
        const TREND_ICONS = ['trending_up', 'trending_down'] as const;
        function fileIcon(kind: string) {
          if (kind === 'folder') return 'folder';
          switch (kind) {
            case 'table': return 'table_chart';
            default: return 'description';
          }
        }
        const stateIcon = (ok: boolean) => (ok ? 'check_circle' : 'warning');
      `),
    ).toEqual([
      'check_circle', 'description', 'error', 'folder', 'info', 'table_chart', 'trending_down',
      'trending_up', 'warning',
    ]);
  });

  it('a parameter named for an icon: its default and the arguments passed for it in the file', () => {
    expect(
      tsx(`
        const emptyCard = (icon: string, title: string) => <EmptyState icon={icon} title={title} />;
        function row(label: string, leadingIcon = 'chevron_right') { return label + leadingIcon; }
        const a = emptyCard('folder_off', 'title');
        const b = row('label', 'person_off');
      `),
    ).toEqual(['chevron_right', 'folder_off', 'person_off']);
  });

  it('an assignment to something named for an icon', () => {
    expect(ts(`let icon; icon = 'lock'; row.icon = done ? 'check' : 'close';`)).toEqual(['check', 'close', 'lock']);
  });

  it('icon fields in a JSON fixture', () => {
    expect(
      iconNamesInJson(
        JSON.stringify({ rows: [{ id: 'note', icon: 'description', actions: [{ icon: 'edit' }] }], icons: ['add', 'remove'] }),
      ),
    ).toEqual(['add', 'description', 'edit', 'remove']);
  });
});

describe('everything else is ignored', () => {
  it('comments, including quoted and backticked names and JSX in a doc block', () => {
    expect(
      tsx(`
        /** The 'note' list. Renders \`details\` beside "draft"; see <Icon name="token" />. */
        // icon: 'pages'
        const a = <div>{/* <Icon name="domain" /> */}</div>;
      `),
    ).toEqual([]);
  });

  it("a component manual's usage example, in every position the code would count", () => {
    expect(
      tsx(`
        /**
         * EmptyState: a glyph, a title and an action. Example:
         *
         *     <EmptyState icon="folder" title={t('files.none')} />
         *     const rows = [{ icon: 'database', label: 'Sources' }];
         *     const STATUS_ICONS = ['cloud_done', 'cloud_off'] as const;
         *
         * @example <Icon name="inventory_2" />
         */
        export const EmptyState = (props) => <Icon name={props.icon} />;
      `),
    ).toEqual([]);
  });

  it('ordinary strings: ids, variants, comparisons, arguments, types, text', () => {
    expect(
      tsx(`
        type Kind = 'note' | 'draft';
        const tabs = ['note', 'details', 'pages'] as const;
        const [tab, setTab] = createSignal('details');
        const kind: Kind = typeof value === 'function' ? 'note' : 'draft';
        localStorage.getItem('token');
        const a = <Tabs value="pages" variant="label" id="domain" class="title">note's "draft"</Tabs>;
        const b = { id: 'note', label: t('title'), icon: t('token') };
      `),
    ).toEqual([]);
  });

  it('object keys, even under an icon-named map, and conditions and case labels', () => {
    expect(
      ts(`
        const kindIcon = { note: 'description', 'draft': 'edit', details: other ? 'info' : 'help' };
        const fields = { note: 1, 'token': 2 };
        function rowIcon(kind: string) {
          if (kind === 'pages') return 'article';
          switch (kind) { case 'domain': return 'public'; default: return 'circle'; }
        }
        const icon = kind === 'title' ? 'check' : 'close';
      `),
    ).toEqual(['article', 'check', 'circle', 'close', 'description', 'edit', 'help', 'info', 'public']);
  });

  it('names that are about an icon without naming one', () => {
    expect(
      tsx(`const a = <Button icon="add" iconOnly iconPosition="label" iconClass="title" size="icon-sm" />;`),
    ).toEqual(['add']);
  });

  it('values that are not shaped like a name, and runtime template literals', () => {
    expect(
      ts(`
        const a = { icon: '/assets/icons/icon.svg' };
        const b = { icon: \`arrow_\${dir}\` };
        const c = { icon: 'Not A Name' };
      `),
    ).toEqual([]);
  });

  it('JSON keys and values under keys that are not named for an icon', () => {
    expect(
      iconNamesInJson(
        JSON.stringify({ note: 'details', id: 'draft', state: 'pages', tags: ['domain', 'token'], title: { label: 'note' } }),
      ),
    ).toEqual([]);
  });
});

describe('declaring a name the scan cannot reach', () => {
  it('a const named …Icons declares the results of a computed name', () => {
    expect(
      tsx(`
        const DIRECTION_ICONS = ['arrow_back', 'arrow_forward'] as const;
        const a = <Icon name={\`arrow_\${dir}\`} />;
        const b = <Icon name={DIRECTION_ICONS[index]} />;
      `),
    ).toEqual(['arrow_back', 'arrow_forward']);
  });

  it('the same list under a name that does not end in icon(s) declares nothing', () => {
    expect(ts(`const DIRECTIONS = ['arrow_back', 'arrow_forward'];`)).toEqual([]);
    expect(ts(`const iconDirections = ['arrow_back', 'arrow_forward'];`)).toEqual([]);
  });
});

describe('which files are scanned', () => {
  const root = mkdtempSync(join(tmpdir(), 'icon-scan-'));
  afterAll(() => rmSync(root, { recursive: true, force: true }));
  const put = (path, text) => {
    mkdirSync(dirname(join(root, path)), { recursive: true });
    writeFileSync(join(root, path), text);
  };
  put('src/routes/page.tsx', `export default () => <Icon name="search" />;`);
  put('src/nav.ts', `export const nav = [{ id: 'note', icon: 'dashboard' }];`);
  put('public/mock/en/rows.json', JSON.stringify({ rows: [{ note: 'details', icon: 'folder' }] }));
  /* None of these may contribute, although every one writes a name in an icon position. */
  put('src/routes/page.test.tsx', `const a = <Icon name="note" />;`);
  put('src/nav.spec.ts', `const b = { icon: 'draft' };`);
  put('src/__tests__/helper.ts', `export const c = { icon: 'pages' };`);
  put('src/generated/icon-font.ts', `export const ICON_FONT = { "icons": ["token"] };`);
  put('src/locales/en.ts', `export default { icon: 'details', note: 'note' };`);
  put('public/assets/locales/zh.json', JSON.stringify({ icon: 'domain', note: 'note' }));
  put('src/styles/index.css', `.a::before { content: 'title'; }`);
  /* Read, but its glyph names are only in its manual's example: none is cut. */
  put('src/components/ui/EmptyState.tsx', `/** Example: <EmptyState icon="database" />, { icon: 'inventory_2' } */\nexport const EmptyState = (p) => <Icon name={p.icon} />;`);

  it('reads the app and the fixtures; skips tests, generated files, locales and CSS', () => {
    expect(scannedFiles(root).map((file) => file.slice(root.length + 1).replaceAll('\\', '/'))).toEqual([
      'public/mock/en/rows.json',
      'src/components/ui/EmptyState.tsx',
      'src/nav.ts',
      'src/routes/page.tsx',
    ]);
  });

  it('resolves the candidates against the font inventory', () => {
    const { icons, candidates } = scanIcons(root);
    expect(candidates).toEqual(['dashboard', 'folder', 'search']);
    expect(icons).toEqual(['dashboard', 'folder', 'search']);
  });

  it('refuses a file it cannot parse rather than skipping it', () => {
    expect(() => tsx(`const a = <Icon name="search" ;`)).toThrow(/cannot parse fixture\.tsx/);
  });
});

describe('extra JSON directories an app lists beside the scanner', () => {
  const root = mkdtempSync(join(tmpdir(), 'icon-scan-extra-'));
  afterAll(() => rmSync(root, { recursive: true, force: true }));
  const put = (path, text) => {
    mkdirSync(dirname(join(root, path)), { recursive: true });
    writeFileSync(join(root, path), text);
  };
  put('src/page.tsx', `export default () => <Icon name="search" />;`);
  put('public/packs/patrol/pack.json', JSON.stringify({ robots: [{ id: 'note', icon: 'smart_toy' }] }));

  it('reads none without the list, as the template has none', () => {
    expect(scanIcons(root).candidates).toEqual(['search']);
  });

  it('reads each listed directory as it reads the mock fixtures', () => {
    put('scripts/icon-sources.json', JSON.stringify({ json: ['public/packs'] }));
    expect(scannedFiles(root).map((file) => file.slice(root.length + 1).replaceAll('\\', '/'))).toEqual([
      'public/packs/patrol/pack.json',
      'src/page.tsx',
    ]);
    expect(scanIcons(root).candidates).toEqual(['search', 'smart_toy']);
  });

  it('refuses a list that is not one', () => {
    put('scripts/icon-sources.json', JSON.stringify({ json: 'public/packs' }));
    expect(() => scannedFiles(root)).toThrow(/must be a list of directories/);
  });
});
