'use strict';
// Markdown and emoji. Output is built as DOM nodes, never as an HTML string,
// so message text cannot inject markup.

const EMOJI = {
  Smileys: '😀 grinning 😄 smile 😁 grin 😆 laughing 😅 sweat_smile 🤣 rofl 😂 joy 🙂 slight_smile 🙃 upside_down 😉 wink 😊 blush 😇 innocent 🥰 smiling_hearts 😍 heart_eyes 🤩 star_struck 😘 kiss 😋 yum 😜 crazy_tongue 🤪 zany 😝 tongue 🤗 hug 🤭 giggle 🤫 shush 🤔 thinking 🤐 zipper_mouth 🤨 raised_eyebrow 😐 neutral 😑 expressionless 😶 no_mouth 😏 smirk 😒 unamused 🙄 eye_roll 😬 grimace 😌 relieved 😔 pensive 😴 sleeping 😷 mask 🤒 sick 🤕 hurt 🤢 nauseated 🤮 vomit 🤧 sneeze 🥵 hot 🥶 cold 🥴 woozy 🤯 mind_blown 🤠 cowboy 🥳 party 😎 cool 🤓 nerd 🧐 monocle 😕 confused 😟 worried 🙁 frown 😮 open_mouth 😲 astonished 😳 flushed 🥺 pleading 😨 fearful 😰 anxious 😢 cry 😭 sob 😱 scream 😖 confounded 😞 disappointed 😓 sweat 😩 weary 😫 tired 🥱 yawn 😤 triumph 😡 rage 😠 angry 🤬 cursing 😈 smiling_imp 💀 skull 💩 poop 🤡 clown 👻 ghost 👽 alien 🤖 robot 🙈 see_no_evil 🙉 hear_no_evil 🙊 speak_no_evil',
  Gestures: '👍 thumbsup 👎 thumbsdown 👌 ok_hand 🤌 pinched ✌️ peace 🤞 crossed_fingers 🤟 love_you 🤘 metal 🤙 call_me 👈 point_left 👉 point_right 👆 point_up 👇 point_down ☝️ one 👋 wave 🤚 back_hand ✋ hand 🖖 vulcan 👏 clap 🙌 raised_hands 👐 open_hands 🤝 handshake 🙏 pray 💪 muscle 👊 punch ✊ fist ✍️ writing 👀 eyes 🧠 brain 🤷 shrug 🤦 facepalm 🙋 raising_hand 🙅 no_good 🙆 ok_person 🏃 running 💃 dancer 🕺 dancing',
  Hearts: '❤️ heart 🧡 orange_heart 💛 yellow_heart 💚 green_heart 💙 blue_heart 💜 purple_heart 🖤 black_heart 🤍 white_heart 💔 broken_heart 💕 two_hearts 💖 sparkling_heart 💯 100 💥 boom 💢 anger 💦 sweat_drops 💤 zzz ✨ sparkles 🔥 fire ⭐ star 🌟 glowing_star 🎉 tada 🎊 confetti 🎈 balloon 🎁 gift 🎂 birthday 🏆 trophy 🥇 gold',
  Nature: '🐶 dog 🐱 cat 🐭 mouse 🐰 rabbit 🦊 fox 🐻 bear 🐼 panda 🐯 tiger 🦁 lion 🐮 cow 🐷 pig 🐸 frog 🐵 monkey 🐔 chicken 🐧 penguin 🦉 owl 🦄 unicorn 🐝 bee 🐛 bug 🦋 butterfly 🐢 turtle 🐍 snake 🐙 octopus 🐟 fish 🐬 dolphin 🐘 elephant 🌵 cactus 🌲 tree 🌱 seedling 🍀 clover 🌹 rose 🌻 sunflower 🌍 earth 🌙 moon ☀️ sun ⛅ cloudy 🌧️ rain ⚡ zap ❄️ snow 🌈 rainbow 🌊 ocean',
  Food: '🍎 apple 🍌 banana 🍉 watermelon 🍇 grapes 🍓 strawberry 🥭 mango 🍍 pineapple 🥑 avocado 🌶️ chili 🌽 corn 🍞 bread 🧀 cheese 🥚 egg 🍔 burger 🍟 fries 🍕 pizza 🌮 taco 🍜 noodles 🍛 curry 🍚 rice 🍣 sushi 🍦 icecream 🍩 donut 🍪 cookie 🍫 chocolate 🍿 popcorn ☕ coffee 🍵 tea 🍺 beer 🍻 cheers 🍷 wine 🥂 toast',
  Things: '⚽ soccer 🏀 basketball 🏏 cricket 🎾 tennis 🎮 game 🎲 dice 🎯 dart 🎵 music 🎸 guitar 🎧 headphones 🎬 movie 📷 camera 📱 phone 💻 laptop ⌨️ keyboard 💡 idea 🔋 battery 🔌 plug 🔧 wrench 🔨 hammer ⚙️ gear 🔒 lock 🔑 key 📎 paperclip 📌 pin 📅 calendar 📈 chart 📝 memo 📚 books ✉️ email 📦 package 💰 money 🛒 cart ⏰ alarm ⏳ hourglass 🚗 car 🚌 bus 🚲 bike 🚆 train ✈️ airplane 🚀 rocket 🏠 house 🏢 office 🏖️ beach ⛰️ mountain',
  Symbols: '✅ check ❌ x ❓ question ❗ exclamation ⚠️ warning 🚫 prohibited ♻️ recycle ➕ plus ➖ minus ➡️ arrow_right ⬅️ arrow_left ⬆️ arrow_up ⬇️ arrow_down 🔄 refresh 🔴 red 🟠 orange 🟡 yellow 🟢 green 🔵 blue 🟣 purple ⚫ black ⚪ white 🏁 finish 🚩 flag',
};
const SHORTCODES = new Map([['+1', '👍'], ['-1', '👎'], ['lol', '😂']]);
for (const [group, s] of Object.entries(EMOJI)) {
  const w = s.split(' ');
  EMOJI[group] = [];
  for (let i = 0; i < w.length; i += 2) {
    EMOJI[group].push([w[i], w[i + 1]]);
    SHORTCODES.set(w[i + 1], w[i]);
  }
}

let onlyEmoji = /^(?:\p{Extended_Pictographic}\s*){1,3}$/u;
try { onlyEmoji = new RegExp('^(?:\\p{RGI_Emoji}\\s*){1,3}$', 'v'); } catch { /* older browser */ }

const INLINE = new RegExp([
  /\\([\\`*_~[\]()#>:.+-])/,                                // 1 escape
  /(`+)([^`]|[^`][^]*?[^`])\2(?!`)/,                         // 2,3 code
  /\[([^\]\n]{1,500})\]\((https?:\/\/[^\s)]+|mailto:[^\s)]+)\)/, // 4,5 link
  /(https?:\/\/[^\s<>]+)/,                                   // 6 bare url
  /\*\*(?=\S)([^]+?)\*\*(?!\*)/,                             // 7 bold
  /(?<![\p{L}\p{N}_])__(?=\S)([^]+?)__(?![\p{L}\p{N}_])/,    // 8 bold
  /(?<![\p{L}\p{N}*])\*(?=[^\s*])([^*\n]*[^\s*])\*(?![\p{L}\p{N}*])/,                     // 9 italic
  /(?<![\p{L}\p{N}_])_(?=[^\s_])([^\n]*?[^\s_])_(?![\p{L}\p{N}_])/, // 10 italic
  /~~(?=\S)([^]+?)~~/,                                       // 11 strike
  /:([a-z0-9_+-]{1,20}):/,                                   // 12 emoji
].map(r => r.source).join('|'), 'gu');

function mdInline(text, depth = 0) {
  const out = document.createDocumentFragment();
  const wrap = (tag, inner) => {
    const e = document.createElement(tag);
    e.append(depth < 6 ? mdInline(inner, depth + 1) : inner);
    out.append(e);
    return e;
  };
  const link = (e, url) => {
    e.href = url; e.target = '_blank'; e.rel = 'noopener noreferrer';
  };
  let at = 0;
  for (const m of text.matchAll(INLINE)) {
    out.append(text.slice(at, m.index));
    at = m.index + m[0].length;
    if (m[1]) out.append(m[1]);
    else if (m[2]) {
      const c = document.createElement('code');
      c.textContent = m[3];
      out.append(c);
    } else if (m[4]) link(wrap('a', m[4]), m[5]);
    else if (m[6]) {
      // Leave sentence punctuation, and an unmatched ")", outside the link.
      let url = m[6].replace(/[.,;:!?'"*_~]+$/, '');
      if (url.endsWith(')') && !url.includes('(')) url = url.slice(0, -1);
      const a = document.createElement('a');
      a.textContent = url;
      link(a, url);
      out.append(a, m[6].slice(url.length));
    } else if (m[7] || m[8]) wrap('strong', m[7] || m[8]);
    else if (m[9] || m[10]) wrap('em', m[9] || m[10]);
    else if (m[11]) wrap('del', m[11]);
    else out.append(SHORTCODES.get(m[12]) || m[0]);
  }
  out.append(text.slice(at));
  return out;
}

const LIST = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;

function markdown(text, depth = 0) {
  const out = document.createDocumentFragment();
  const add = (tag, ...kids) => {
    const e = document.createElement(tag);
    e.append(...kids);
    out.append(e);
    return e;
  };
  const lines = text.split('\n');
  let para = [];
  const flush = () => {
    if (para.length) add('p', mdInline(para.join('\n')));
    para = [];
  };
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    let m;
    if (/^\s*```/.test(line)) {
      let end = i + 1;
      while (end < lines.length && !/^\s*```\s*$/.test(lines[end])) end++;
      const one = line.match(/^\s*```(.+?)```\s*$/);
      if (one || end < lines.length) {
        flush();
        const code = document.createElement('code');
        code.textContent = one ? one[1] : lines.slice(i + 1, end).join('\n');
        add('pre', code);
        if (!one) i = end;
        continue;
      }
    }
    if (!line.trim()) { flush(); continue; }
    if (depth < 5) {
      if ((m = line.match(/^(#{1,3})\s+(.+)$/))) {
        flush();
        add('h' + (m[1].length + 2), mdInline(m[2]));
        continue;
      }
      if (/^\s*>/.test(line)) {
        flush();
        const q = [];
        for (; i < lines.length && /^\s*>/.test(lines[i]); i++) q.push(lines[i].replace(/^\s*> ?/, ''));
        i--;
        add('blockquote', markdown(q.join('\n'), depth + 1));
        continue;
      }
      if ((m = line.match(LIST))) {
        flush();
        const base = m[1].length, ordered = /\d/.test(m[2]);
        const list = add(ordered ? 'ol' : 'ul');
        if (ordered) list.start = parseInt(m[2], 10);
        let sub = [], li = null;
        const close = () => {
          if (li && sub.length) li.append(markdown(sub.join('\n'), depth + 1));
          sub = [];
        };
        for (; i < lines.length && lines[i].trim(); i++) {
          const n = lines[i].match(LIST);
          if (n && n[1].length < base + 2) {
            if (/\d/.test(n[2]) !== ordered) break;
            close();
            li = document.createElement('li');
            li.append(mdInline(n[3]));
            list.append(li);
          } else if (/^\s{2,}/.test(lines[i])) sub.push(lines[i].slice(2));
          else break;
        }
        close();
        i--;
        continue;
      }
    }
    para.push(line);
  }
  flush();
  return out;
}

// One-line plain text, for previews and notifications.
function plainText(text) {
  return [...markdown(text.slice(0, 300)).childNodes].map(n => n.textContent).join(' ').replace(/\s+/g, ' ').trim();
}
