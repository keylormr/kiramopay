import fs from 'fs';
import path from 'path';

// Las paginas publicas (politica de privacidad y solicitud de eliminacion) son
// HTML estatico: no pasan por i18n. Las dos mandaban a un "contacto de
// privacidad" que la politica dejaba como [DEFINIR]. Hoy el contacto es el
// correo de soporte, escrito como enlace mailto.
const raiz = process.cwd();
const privacidad = fs.readFileSync(path.join(raiz, 'public/privacidad/index.html'), 'utf-8');
const eliminar = fs.readFileSync(path.join(raiz, 'public/eliminar-cuenta/index.html'), 'utf-8');

const MAILTO = 'href="mailto:soporte@kiramopay.com"';

describe('politica de privacidad: contacto', () => {
  const seccion = /<h2 id="contacto">[\s\S]*?<\/p>/.exec(privacidad)?.[0] ?? '';

  it('la seccion de contacto existe', () => {
    expect(seccion).not.toBe('');
  });

  it('da el correo de soporte como enlace', () => {
    expect(seccion).toContain(MAILTO);
    expect(seccion).toContain('>soporte@kiramopay.com</a>');
  });

  it('ya no deja el correo de contacto como pendiente de definir', () => {
    expect(privacidad).not.toMatch(/DEFINIR correo de contacto/);
  });
});

describe('politica de privacidad: version final', () => {
  it('no tiene marcas pendientes, aviso de borrador ni noindex, y nombra al responsable', () => {
    expect(privacidad).not.toMatch(/DEFINIR|CONFIRMAR/);
    expect(privacidad).not.toMatch(/borrador/i);
    expect(privacidad).not.toMatch(/noindex/i);
    // Decision del dueno: el responsable se nombra por su nombre comercial.
    expect(privacidad).toContain('<strong>JurisAI</strong>');
    expect(privacidad).not.toMatch(/Sociedad An[oó]nima/i);
  });
});

describe('paginas publicas: estilos y letra', () => {
  // El service worker guarda los .css la primera vez y no los vuelve a pedir:
  // sin version en la direccion, quien ya entro ve el HTML nuevo con el estilo
  // viejo.
  it('las dos piden la misma version de legal.css', () => {
    const version = (html: string) => /href="\/legal\.css\?v=(\d+)"/.exec(html)?.[1];
    expect(version(privacidad)).toBeDefined();
    expect(version(eliminar)).toBe(version(privacidad));
  });

  it('la letra publicada es la misma de la app', () => {
    const publicada = fs.readFileSync(path.join(raiz, 'public/fonts/Geist-Variable.woff2'));
    const deLaApp = fs.readFileSync(path.join(raiz, 'src/assets/fonts/geist/Geist-Variable.woff2'));
    expect(publicada.equals(deLaApp)).toBe(true);
  });

  it('cada enlace del indice lleva a una seccion que existe', () => {
    const indice = /<nav class="indice"[\s\S]*?<\/nav>/.exec(privacidad)?.[0] ?? '';
    const destinos = [...indice.matchAll(/href="#([\w-]+)"/g)].map((m) => m[1]);
    expect(destinos).toHaveLength(11);
    for (const id of destinos) expect(privacidad).toContain(`<h2 id="${id}">`);
  });
});

describe('pagina de eliminar cuenta: contacto', () => {
  it('quien no puede usar el formulario sabe a donde escribir, con el enlace', () => {
    const sinJs = /<noscript>[\s\S]*?<\/noscript>/.exec(eliminar)?.[0] ?? '';
    expect(sinJs).toContain(MAILTO);
    expect(sinJs).not.toMatch(/contacto de privacidad que figura/);
  });
});
