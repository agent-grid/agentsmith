// Lucide icons (https://lucide.dev), v1.77.0, ISC licence: see LICENSE in this
// directory. Only the icons the dashboard uses are vendored here, as element
// data, and built with DOM APIs (no innerHTML, no network). Strokes use
// currentColor so the surrounding text colour (a token) drives the colour.
import { h, s } from '../dom.js';

const NODES = {
  'sun': [['circle',{cx:'12',cy:'12',r:'4'}],['path',{d:'M12 2v2'}],['path',{d:'M12 20v2'}],['path',{d:'m4.93 4.93 1.41 1.41'}],['path',{d:'m17.66 17.66 1.41 1.41'}],['path',{d:'M2 12h2'}],['path',{d:'M20 12h2'}],['path',{d:'m6.34 17.66-1.41 1.41'}],['path',{d:'m19.07 4.93-1.41 1.41'}]],
  'moon': [['path',{d:'M20.985 12.486a9 9 0 1 1-9.473-9.472c.405-.022.617.46.402.803a6 6 0 0 0 8.268 8.268c.344-.215.825-.004.803.401'}]],
  'monitor': [['rect',{width:'20',height:'14',x:'2',y:'3',rx:'2'}],['line',{x1:'8',x2:'16',y1:'21',y2:'21'}],['line',{x1:'12',x2:'12',y1:'17',y2:'21'}]],
  'log-out': [['path',{d:'m16 17 5-5-5-5'}],['path',{d:'M21 12H9'}],['path',{d:'M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4'}]],
  'log-in': [['path',{d:'m10 17 5-5-5-5'}],['path',{d:'M15 12H3'}],['path',{d:'M15 3h4a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2h-4'}]],
  'layout-dashboard': [['rect',{width:'7',height:'9',x:'3',y:'3',rx:'1'}],['rect',{width:'7',height:'5',x:'14',y:'3',rx:'1'}],['rect',{width:'7',height:'9',x:'14',y:'12',rx:'1'}],['rect',{width:'7',height:'5',x:'3',y:'16',rx:'1'}]],
  'server': [['rect',{width:'20',height:'8',x:'2',y:'2',rx:'2',ry:'2'}],['rect',{width:'20',height:'8',x:'2',y:'14',rx:'2',ry:'2'}],['line',{x1:'6',x2:'6.01',y1:'6',y2:'6'}],['line',{x1:'6',x2:'6.01',y1:'18',y2:'18'}]],
  'list-checks': [['path',{d:'M13 5h8'}],['path',{d:'M13 12h8'}],['path',{d:'M13 19h8'}],['path',{d:'m3 17 2 2 4-4'}],['path',{d:'m3 7 2 2 4-4'}]],
  'folder-git-2': [['path',{d:'M18 19a5 5 0 0 1-5-5v8'}],['path',{d:'M9 20H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h3.9a2 2 0 0 1 1.69.9l.81 1.2a2 2 0 0 0 1.67.9H20a2 2 0 0 1 2 2v5'}],['circle',{cx:'13',cy:'12',r:'2'}],['circle',{cx:'20',cy:'19',r:'2'}]],
  'gauge': [['path',{d:'m12 14 4-4'}],['path',{d:'M3.34 19a10 10 0 1 1 17.32 0'}]],
  'chart-column': [['path',{d:'M3 3v16a2 2 0 0 0 2 2h16'}],['path',{d:'M18 17V9'}],['path',{d:'M13 17V5'}],['path',{d:'M8 17v-3'}]],
  'settings': [['path',{d:'M9.671 4.136a2.34 2.34 0 0 1 4.659 0 2.34 2.34 0 0 0 3.319 1.915 2.34 2.34 0 0 1 2.33 4.033 2.34 2.34 0 0 0 0 3.831 2.34 2.34 0 0 1-2.33 4.033 2.34 2.34 0 0 0-3.319 1.915 2.34 2.34 0 0 1-4.659 0 2.34 2.34 0 0 0-3.32-1.915 2.34 2.34 0 0 1-2.33-4.033 2.34 2.34 0 0 0 0-3.831A2.34 2.34 0 0 1 6.35 6.051a2.34 2.34 0 0 0 3.319-1.915'}],['circle',{cx:'12',cy:'12',r:'3'}]],
  'copy': [['rect',{width:'14',height:'14',x:'8',y:'8',rx:'2',ry:'2'}],['path',{d:'M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2'}]],
  'check': [['path',{d:'M20 6 9 17l-5-5'}]],
  'refresh-cw': [['path',{d:'M3 12a9 9 0 0 1 9-9 9.75 9.75 0 0 1 6.74 2.74L21 8'}],['path',{d:'M21 3v5h-5'}],['path',{d:'M21 12a9 9 0 0 1-9 9 9.75 9.75 0 0 1-6.74-2.74L3 16'}],['path',{d:'M8 16H3v5'}]],
  'trash-2': [['path',{d:'M10 11v6'}],['path',{d:'M14 11v6'}],['path',{d:'M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6'}],['path',{d:'M3 6h18'}],['path',{d:'M8 6V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2'}]],
  'plus': [['path',{d:'M5 12h14'}],['path',{d:'M12 5v14'}]],
  'x': [['path',{d:'M18 6 6 18'}],['path',{d:'m6 6 12 12'}]],
  'circle-pause': [['circle',{cx:'12',cy:'12',r:'10'}],['line',{x1:'10',x2:'10',y1:'15',y2:'9'}],['line',{x1:'14',x2:'14',y1:'15',y2:'9'}]],
  'circle-play': [['path',{d:'M9 9.003a1 1 0 0 1 1.517-.859l4.997 2.997a1 1 0 0 1 0 1.718l-4.997 2.997A1 1 0 0 1 9 14.996z'}],['circle',{cx:'12',cy:'12',r:'10'}]],
  'ban': [['circle',{cx:'12',cy:'12',r:'10'}],['path',{d:'M4.929 4.929 19.07 19.071'}]],
  'pencil': [['path',{d:'M21.174 6.812a1 1 0 0 0-3.986-3.987L3.842 16.174a2 2 0 0 0-.5.83l-1.321 4.352a.5.5 0 0 0 .623.622l4.353-1.32a2 2 0 0 0 .83-.497z'}],['path',{d:'m15 5 4 4'}]],
  'tag': [['path',{d:'M12 2H4a2 2 0 0 0-2 2v8l9 9a2 2 0 0 0 2.8 0l7.2-7.2a2 2 0 0 0 0-2.8Z'}],['circle',{cx:'7.5',cy:'7.5',r:'.5'}]],
  'filter-x': [['path',{d:'M12.531 3H3a1 1 0 0 0-.742 1.67l7.225 7.989A2 2 0 0 1 10 14v6a1 1 0 0 0 .553.895l2 1A1 1 0 0 0 14 21v-7a2 2 0 0 1 .517-1.341l.427-.473'}],['path',{d:'m16.5 3.5 5 5'}],['path',{d:'m21.5 3.5-5 5'}]],
  'terminal': [['path',{d:'M12 19h8'}],['path',{d:'m4 17 6-6-6-6'}]],
  'chevrons-down': [['path',{d:'m7 6 5 5 5-5'}],['path',{d:'m7 13 5 5 5-5'}]],
  'save': [['path',{d:'M15.2 3a2 2 0 0 1 1.4.6l3.8 3.8a2 2 0 0 1 .6 1.4V19a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2z'}],['path',{d:'M17 21v-7a1 1 0 0 0-1-1H8a1 1 0 0 0-1 1v7'}],['path',{d:'M7 3v4a1 1 0 0 0 1 1h7'}]],
  'info': [['circle',{cx:'12',cy:'12',r:'10'}],['path',{d:'M12 16v-4'}],['path',{d:'M12 8h.01'}]],
  'circle-alert': [['circle',{cx:'12',cy:'12',r:'10'}],['line',{x1:'12',x2:'12',y1:'8',y2:'12'}],['line',{x1:'12',x2:'12.01',y1:'16',y2:'16'}]],
  'arrow-right': [['path',{d:'M5 12h14'}],['path',{d:'m12 5 7 7-7 7'}]],
  'chevron-right': [['path',{d:'m9 18 6-6-6-6'}]],
  'arrow-left': [['path',{d:'m12 19-7-7 7-7'}],['path',{d:'M19 12H5'}]],
  'ellipsis': [['circle',{cx:'12',cy:'12',r:'1'}],['circle',{cx:'19',cy:'12',r:'1'}],['circle',{cx:'5',cy:'12',r:'1'}]],
  'plug': [['path',{d:'M12 22v-5'}],['path',{d:'M9 8V2'}],['path',{d:'M15 8V2'}],['path',{d:'M18 8v5a4 4 0 0 1-4 4h-4a4 4 0 0 1-4-4V8Z'}]],
  'table': [['path',{d:'M12 3v18'}],['rect',{width:'18',height:'18',x:'3',y:'3',rx:'2'}],['path',{d:'M3 9h18'}],['path',{d:'M3 15h18'}]],
  // Platform glyphs (platform.js): neutral shapes, not vendor logos.
  'command': [['path',{d:'M15 6v12a3 3 0 1 0 3-3H6a3 3 0 1 0 3 3V6a3 3 0 1 0-3 3h12a3 3 0 1 0-3-3'}]],
  'square-terminal': [['path',{d:'m7 11 2-2-2-2'}],['path',{d:'M11 13h4'}],['rect',{width:'18',height:'18',x:'3',y:'3',rx:'2',ry:'2'}]],
  'app-window': [['rect',{x:'2',y:'4',width:'20',height:'16',rx:'2'}],['path',{d:'M10 4v4'}],['path',{d:'M2 8h20'}],['path',{d:'M6 4v4'}]],
  'book-open': [['path',{d:'M12 5v16'}],['path',{d:'M20.001 19A2 2 0 0022 17V5a2 2 0 00-1.999-2L16 3.002A5 5 0 0012 5a5 5 0 00-4-2H4a2 2 0 00-2 2v12a2 2 0 001.999 2H8a5 5 0 014 2 5 5 0 014-2z'}]],
  'external-link': [['path',{d:'M15 3h6v6'}],['path',{d:'M10 14 21 3'}],['path',{d:'M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6'}]],
  'maximize-2': [['path',{d:'M15 3h6v6'}],['path',{d:'m21 3-7 7'}],['path',{d:'m3 21 7-7'}],['path',{d:'M9 21H3v-6'}]],
};

// lucide(name) → a decorative 24-grid SVG, sized by CSS (.ico). The control
// that holds it carries the accessible name.
export function lucide(name, { size = 16 } = {}) {
  if (!Object.prototype.hasOwnProperty.call(NODES, name)) throw new Error(`unknown icon ${name}`);
  const nodes = NODES[name];
  return s('svg', {
    class: 'ico', width: size, height: size, viewBox: '0 0 24 24', fill: 'none',
    stroke: 'currentColor', 'stroke-width': 2, 'stroke-linecap': 'round', 'stroke-linejoin': 'round',
    'aria-hidden': 'true', focusable: 'false',
  }, nodes.map(([tag, attrs]) => s(tag, attrs)));
}

// Icon plus a text label inside a control. Use setLabel to change the text
// later without dropping the icon.
export function withIcon(name, text) {
  return [lucide(name), h('span', { class: 'lbl' }, text)];
}

export function setLabel(btn, text) {
  const l = btn.querySelector('.lbl');
  if (l) l.textContent = text; else btn.textContent = text;
}

export const ICON_NAMES = Object.keys(NODES);
