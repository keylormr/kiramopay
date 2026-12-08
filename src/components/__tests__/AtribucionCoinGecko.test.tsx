import { render, screen, fireEvent } from '@testing-library/react';
import { Capacitor } from '@capacitor/core';
import { LanguageProvider } from '@/i18n/LanguageContext';
import { AtribucionCoinGecko } from '../cripto/AtribucionCoinGecko';

// Usar la API de Coingecko obliga a acreditarla donde se ven sus precios, con
// enlace a su sitio. Y solo ahi: sin backend los precios son simulados.

const pintar = () => render(<LanguageProvider><AtribucionCoinGecko /></LanguageProvider>);

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('kiramopay_language', 'es');
  vi.stubEnv('VITE_API_URL', 'https://api.ejemplo.test');
});

afterEach(() => {
  vi.unstubAllEnvs();
  vi.restoreAllMocks();
});

describe('AtribucionCoinGecko', () => {
  it('enlaza a coingecko.com en otra pestana', () => {
    pintar();

    const enlace = screen.getByRole('link', { name: 'Datos proporcionados por Coingecko' });
    expect(enlace).toHaveAttribute('href', 'https://www.coingecko.com');
    expect(enlace).toHaveAttribute('target', '_blank');
    expect(enlace).toHaveAttribute('rel', 'noopener noreferrer');
  });

  it('en ingles dice el mensaje que piden los terminos', async () => {
    localStorage.setItem('kiramopay_language', 'en');
    pintar();

    expect(await screen.findByRole('link', { name: 'Powered by Coingecko' })).toBeInTheDocument();
  });

  it('en el telefono la abre el navegador del sistema, no la app', () => {
    vi.spyOn(Capacitor, 'isNativePlatform').mockReturnValue(true);
    const abrir = vi.spyOn(window, 'open').mockImplementation(() => null);
    pintar();

    const siguioElEnlace = fireEvent.click(screen.getByRole('link'));

    expect(abrir).toHaveBeenCalledWith('https://www.coingecko.com', '_system');
    expect(siguioElEnlace).toBe(false);
  });

  it('sin backend los precios son simulados y no se le atribuyen', () => {
    vi.stubEnv('VITE_API_URL', '');
    pintar();

    expect(screen.queryByRole('link')).toBeNull();
  });
});
