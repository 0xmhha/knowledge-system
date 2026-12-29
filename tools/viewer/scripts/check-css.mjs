// Fails when a style sheet names a color, a font or a font size itself instead of
// using a variable of app/globals.css. The two blocks of color variables there
// have to define the same names: one that only the dark theme has would also show
// up, wrong, in the light one.
import console from 'node:console';
import { readFileSync, readdirSync } from 'node:fs';
import { dirname, join } from 'node:path';
import process from 'node:process';
import { fileURLToPath } from 'node:url';

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..');
const VARIABLES_FILE = join('app', 'globals.css');
const COLOR = /#[0-9a-f]{3,8}\b|\b(?:rgb|hsl)a?\(/gi;
// A declaration of a font, but not of a variable for one.
const FONT = /(?<![\w-])(font(?:-size|-family)?):\s*([^;}]+)/g;
const FONT_VARIABLES = {
  'font-size': ['var(--fs-'], 'font-family': ['var(--font-'], font: ['var(--fs-', 'var(--font-'],
};
const THEME_BLOCK = /^:root(\[data-theme='light'\])? \{.*?^\}/gms;

// blank keeps the line breaks, so that line numbers stay right.
const blank = text => text.replace(/[^\n]/g, ' ');

function styleSheets(folder) {
  return readdirSync(join(ROOT, folder), { recursive: true })
    .filter(name => name.endsWith('.css'))
    .map(name => join(folder, name));
}

const lineAt = (css, index) => css.slice(0, index).split('\n').length;

function namedColors(file, css) {
  return [...css.matchAll(COLOR)].map(({ 0: color, index }) =>
    `${file}:${lineAt(css, index)}: ${color} is a color of its own. Use a variable of ${VARIABLES_FILE}.`);
}

function namedFonts(file, css) {
  return [...css.matchAll(FONT)]
    .filter(([, property, value]) =>
      value.trim() !== 'inherit' && !FONT_VARIABLES[property].every(name => value.includes(name)))
    .map(({ 0: declaration, index }) =>
      `${file}:${lineAt(css, index)}: "${declaration}" names a font or size of its own. Use a variable of ${VARIABLES_FILE}.`);
}

function unpairedVariables(css) {
  const [dark, light] = [...css.matchAll(THEME_BLOCK)]
    .map(([block]) => new Set([...block.matchAll(/^ {2}(--[\w-]+):/gm)].map(([, name]) => name)));
  if (!dark || !light) return [`${VARIABLES_FILE}: the variables of both themes are missing.`];
  return [...dark.symmetricDifference(light)]
    .map(name => `${VARIABLES_FILE}: ${name} is missing in the ${dark.has(name) ? 'light' : 'dark'} theme.`);
}

const problems = [...styleSheets('app'), ...styleSheets('src')].flatMap(file => {
  const css = readFileSync(join(ROOT, file), 'utf8').replace(/\/\*.*?\*\//gs, blank);
  const fonts = namedFonts(file, css);
  if (file !== VARIABLES_FILE) return [...namedColors(file, css), ...fonts];
  return [...unpairedVariables(css), ...namedColors(file, css.replace(THEME_BLOCK, blank)), ...fonts];
});

for (const problem of problems) console.error(problem);
if (problems.length > 0) process.exitCode = 1;
