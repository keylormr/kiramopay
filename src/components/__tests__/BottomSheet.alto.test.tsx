import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { render, screen } from '@testing-library/react';
import { LanguageProvider } from '@/i18n/LanguageContext';
import { BottomSheet } from '../BottomSheet';

// En una laptop las hojas de dinero (enviar, revisar el envio, el comprobante,
// los QR) se desplazaban por dentro: el tope era el 85 % del alto, y con la
// barra del navegador y la de tareas una pantalla de 1366x768 deja unos 650 px
// utiles, o sea 558 px de hoja. Ahora, en una pantalla ancha, la hoja llega
// hasta 1rem de los bordes y su espaciado se encoge con el alto de la ventana
// (e2e/hojas-caben-en-escritorio.spec.ts lo mide en un navegador). Se lee el
// CSS porque jsdom no lo aplica.

const css = readFileSync(join(process.cwd(), 'src', 'index.css'), 'utf8');

/** El cuerpo de la primera regla `.kp-hoja { ... }` que aparece desde `desde`. */
function reglaDeLaHoja(desde: number): string {
  const regla = /\.kp-hoja \{([^}]*)\}/.exec(css.slice(desde));
  expect(regla, 'falta una regla .kp-hoja').not.toBeNull();
  return regla![1];
}

function hoja() {
  render(
    <LanguageProvider>
      <BottomSheet isOpen onClose={() => {}} title="Hoja">
        <p>contenido</p>
      </BottomSheet>
    </LanguageProvider>,
  );
  return screen.getByRole('dialog');
}

describe('BottomSheet: la hoja se ajusta al alto de la pantalla', () => {
  it('el tope vive en index.css (.kp-hoja), no en un estilo en linea', () => {
    const dialogo = hoja();
    expect(dialogo.className).toContain('kp-hoja');
    expect(dialogo.style.maxHeight).toBe('');
  });

  it('el relleno de la hoja es fijo: no sigue al espaciado que se encoge', () => {
    // HOLGURA_SOMBRA (BottomSheet.sombras.test.tsx) mide lo mismo que este
    // relleno. Con p-6 el relleno seguiria a --spacing y la holgura no.
    const clases = hoja().className.split(/\s+/);
    expect(clases).toContain('p-[1.5rem]');
    expect(clases).not.toContain('p-6');
  });

  it('en el telefono sigue llegando al 85 % del alto', () => {
    const base = reglaDeLaHoja(0);
    expect(base).toContain('max-height: 85vh');
    expect(base).toContain('max-height: 85dvh');
  });

  it('en una pantalla ancha llega hasta 1rem de los bordes y encoge el espaciado con el alto', () => {
    const desde = css.search(/@media \(min-width: 40rem\) \{\s*\.kp-hoja \{/);
    expect(desde, 'falta la regla de pantalla ancha').toBeGreaterThan(-1);

    const ancha = reglaDeLaHoja(desde);
    expect(ancha).toContain('max-height: calc(100dvh - 2rem)');
    // Primero con vh: la propiedad personalizada no se valida al leerla, y un
    // navegador sin dvh perderia todo el espaciado en vez de ignorar la linea.
    expect(ancha).toContain('--spacing: clamp(0.175rem, 100vh / 210, 0.25rem)');

    const conDvh = css.indexOf('@supports (height: 1dvh)', desde);
    expect(conDvh).toBeGreaterThan(desde);
    expect(reglaDeLaHoja(conDvh)).toContain('--spacing: clamp(0.175rem, 100dvh / 210, 0.25rem)');
  });

  it('el espaciado vuelve al de siempre en una pantalla alta y no baja del 70 %', () => {
    const [, minimo, divisor, maximo] = /--spacing: clamp\(([\d.]+)rem, 100dvh \/ (\d+), ([\d.]+)rem\)/.exec(css)!;
    // El de siempre (0.25rem = 4 px) se alcanza a los 840 px de alto.
    expect(Number(maximo)).toBe(0.25);
    expect(Number(maximo) * 16 * Number(divisor)).toBe(840);
    expect(Number(minimo) / Number(maximo)).toBeCloseTo(0.7);
  });
});
