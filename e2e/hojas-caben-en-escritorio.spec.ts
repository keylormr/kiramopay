import { test, expect, type Page } from '@playwright/test';
import { loginAsTestUser } from './helpers';

// En una laptop la hoja de enviar dinero y la de revisar el envio se
// desplazaban por dentro: el tope era el 85 % del alto y, con la barra del
// navegador y la de tareas, una pantalla de 1366x768 deja unos 650 px utiles
// (558 px de hoja). 1280x600 es una pantalla de 1920x1080 al 150 % con el
// navegador. Ahora la hoja llega hasta 1rem de los bordes y su espaciado se
// encoge con el alto de la ventana (index.css, .kp-hoja): las dos caben
// enteras y nada se desplaza adentro.
//
// En el telefono la hoja no cambia: e2e/hoja-de-envio-en-pantalla-chica.spec.ts.

/** Lo que le sobra al contenedor con desplazamiento de la hoja de arriba. */
function sobraDeLaHoja(page: Page) {
  return page
    .getByRole('dialog')
    .last()
    .evaluate((hoja) => {
      let sobra = 0;
      for (const el of [hoja, ...hoja.querySelectorAll('*')]) {
        if (/(auto|scroll)/.test(getComputedStyle(el).overflowY)) {
          sobra = Math.max(sobra, el.scrollHeight - el.clientHeight);
        }
      }
      return sobra;
    });
}

for (const [ancho, alto] of [
  [1366, 657],
  [1280, 600],
] as const) {
  test.describe(`Hojas de enviar en ${ancho}x${alto}`, () => {
    test.use({ viewport: { width: ancho, height: alto } });

    test('enviar y revisar caben enteras, sin desplazamiento interno', async ({ page }) => {
      // La invitacion de la campana se abre sola al entrar y tapa la pantalla.
      await page.addInitScript(() => localStorage.setItem('kiramopay-campana-invitar-2026-09-referidos', '1'));
      await loginAsTestUser(page);

      await page.getByRole('button', { name: 'SINPE', exact: true }).first().click();
      await page.getByRole('button', { name: 'Enviar', exact: true }).first().click();

      const enviar = page.getByRole('dialog');
      await expect(enviar).toBeVisible();
      await enviar.getByPlaceholder('8888-0000').fill('88887777');
      await enviar.getByPlaceholder('0', { exact: true }).fill('5000');
      await expect(enviar).toBeInViewport({ ratio: 1 });
      expect(await sobraDeLaHoja(page)).toBeLessThanOrEqual(1);

      await enviar.getByRole('button', { name: /^Enviar/ }).click();
      const revisar = page.getByRole('dialog').last();
      await expect(revisar.getByRole('button', { name: /^Enviar/ })).toBeVisible();
      await expect(revisar).toBeInViewport({ ratio: 1 });
      expect(await sobraDeLaHoja(page)).toBeLessThanOrEqual(1);
    });
  });
}
