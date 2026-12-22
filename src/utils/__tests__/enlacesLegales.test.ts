import { SITIO_PUBLICO, RUTA_PRIVACIDAD, RUTA_ELIMINAR_CUENTA } from '../enlacesLegales';

// El APK y la app de iOS abren estas paginas en el navegador del sistema. El
// valor anterior (kiramopay.vercel.app) dejo de servirlas: devolvia la
// aplicacion en vez de la politica, y las tiendas revisan ese enlace.
describe('enlaces legales de las apps instaladas', () => {
  it('apuntan al dominio propio, sin barra final', () => {
    expect(SITIO_PUBLICO).toBe('https://kiramopay.com');
  });

  it('las rutas son las de las paginas publicas', () => {
    expect(RUTA_PRIVACIDAD).toBe('/privacidad');
    expect(RUTA_ELIMINAR_CUENTA).toBe('/eliminar-cuenta');
  });
});
