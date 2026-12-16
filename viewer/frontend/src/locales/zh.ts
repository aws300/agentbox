import type { Dict } from './en';

/**
 * Simplified Chinese. Typed as the WHOLE of `Dict`, not a partial, so a key added to English and
 * not here is a compile error. The strings are the template's `zh.json` where it has them.
 */
export const zh: Dict = {
  page: {
    hello: 'agentbox 查看页',
    intro: '打开 agent 给你的查看链接，就能在这里观看它的云端浏览器。',
    signedOut: '打开查看链接时会要求你登录。',
  },
  view: {
    title: '查看云端浏览器',
    intro: '你的 agent 请求向你展示这个浏览器。在你确认之前不会打开任何内容。',
    browser: '浏览器',
    environment: '环境',
    expires: '链接有效期至',
    confirm: '查看浏览器',
    confirmHint: '链接只能使用一次。之后想再看，请让 agent 重新给一个链接。',
    goneTitle: '这个查看链接已不能使用',
    goneHint: '它已过期、已被使用，或者是为其他账户生成的。请让 agent 重新给一个链接。',
    sdkMissing: '此服务器没有安装实时画面组件。需要管理员添加 AWS DCV Web Client SDK，位置见 viewer 的 README。',
    connecting: '正在连接浏览器…',
    stage: '浏览器的实时画面',
    watching: '现在由 agent 操作，你在观看。',
    driving: '现在由你操作。在你交还控制权之前，agent 处于暂停状态；关闭此页面或让它在后台停留几分钟，控制权也会交还。',
    returnedInactive: '由于此页面一段时间没有活动，控制权已交还 agent。',
    returned: '控制权已交还 agent。',
    take: '接管控制',
    giveBack: '把控制权交还 agent',
    controlUnknown: '服务器没有说明现在由谁操作。',
    endedTitle: '实时画面已结束',
    endedHint: '连接已关闭。想再看，请让 agent 重新给一个链接。',
    overTitle: '这个浏览器已结束',
    overHint: '它已被停止，或已到使用时限。想再用浏览器，请让 agent 重新启动一个。',
    expiredTitle: '这次查看已过期',
    expiredHint: '此页面太久没有活动。想再看，请让 agent 重新给一个链接。',
    lostTitle: '无法打开实时画面',
    lostHint: '链接已被使用，无法重试。请让 agent 重新给一个链接。',
  },
  auth: {
    signingIn: '正在登录…',
    signingOut: '正在退出…',
    idpRejected: '身份提供方拒绝了此次登录。',
  },
  notFound: {
    title: '这个地址没有页面',
    description: '链接可能已过期，或者地址输错了。',
    home: '前往首页',
  },
  profile: {
    openMenu: '打开个人菜单',
    menu: '账户',
    fullScreen: '全屏',
    exitFullScreen: '退出全屏',
    language: '语言',
    logOut: '退出登录',
    logIn: '登录',
  },
  failed: {
    offline: '无法连接服务器',
    offlineHint: '请检查网络连接后重试。',
    refused: '请求未成功',
    retry: '重试',
  },
  theme: {
    appearance: '外观',
    light: '浅色',
    dark: '深色',
    auto: '自动',
  },
};
