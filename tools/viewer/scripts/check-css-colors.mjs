// Fails when a style sheet names a color itself. Only the two blocks of
// variables at the top of app/globals.css may do that, and each has to define
// the same variables: one that only the dark theme has would also show up, wrong,
// in the light one.
import console from 'node:console';
import { readFileSync, readdirSync } from 'node:fs';
import { dirname, join } from 'node:path';
import process from 'node:process';
import { fileURLToPath } from 'node:url';

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..');
const VARIABLES_FILE = join('app', 'globals.css');
const COLOR = /#[0-9a-f]{3,8}\b|\b(?:rgb|hsl)a?\(/gi;
const THEME_BLOCK = /^:root(\[data-theme='light'\])? \{.*?^\}/gms;

// blank keeps the line breaks, so that line numbers stay right.
const blank = text => text.replace(/[^\n]/g, ' ');

function styleSheets(folder) {
  return readdirSync(join(ROOT, folder), { recursive: true })
    .filter(name => name.endsWith('.css'))
    .map(name => join(folder, name));
}

function namedColors(file, css) {
  return [...css.matchAll(COLOR)].map(({ 0: color, index }) => {
    const line = css.slice(0, index).split('\n').length;
    return `${file}:${line}: ${color} is a color of its own. Use a variable of ${VARIABLES_FILE}.`;
  });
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
  if (file !== VARIABLES_FILE) return namedColors(file, css);
  return [...unpairedVariables(css), ...namedColors(file, css.replace(THEME_BLOCK, blank))];
});

for (const problem of problems) console.error(problem);
if (problems.length > 0) process.exitCode = 1;
