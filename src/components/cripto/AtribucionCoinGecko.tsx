import React from 'react';
import { Capacitor } from '@capacitor/core';
import { useLanguage } from '@/i18n/LanguageContext';
import { resolveApiBaseUrl } from '@/api/baseUrl';

export const ENLACE_COINGECKO = 'https://www.coingecko.com';

const TONOS = {
  normal: 'uv-text-secondary',
  /** Sobre el encabezado de la cartera, claro u oscuro segun el tema. */
  encabezado: 'text-[var(--color-text-secondary)] dark:text-white/70',
  /** Sobre la tarjeta de saldo, que es oscura en los dos temas. */
  metal: 'text-[var(--color-text-secondary-dark)]',
};

interface AtribucionCoinGeckoProps {
  tono?: keyof typeof TONOS;
  className?: string;
}

// `_system` deja la direccion en manos del sistema operativo (el navegador del
// telefono), como las paginas publicas en utils/enlacesLegales.
function abrirFueraDeLaApp(e: React.MouseEvent) {
  if (!Capacitor.isNativePlatform()) return;
  e.preventDefault();
  window.open(ENLACE_COINGECKO, '_system');
}

/**
 * La atribucion que Coingecko exige para usar su API (terminos, clausula 4.3):
 * a la vista, junto a los precios, en letra de 10 o mas y con enlace a su sitio.
 * Formato segun https://brand.coingecko.com/resources/attribution-guide, que
 * tambien escribe la marca asi: "Coingecko".
 *
 * Sin backend los precios son simulados, y la misma guia pide no atribuirle
 * datos que no son suyos: ahi no se muestra.
 */
export const AtribucionCoinGecko: React.FC<AtribucionCoinGeckoProps> = ({ tono = 'normal', className = '' }) => {
  const { t } = useLanguage();
  if (!resolveApiBaseUrl()) return null;
  return (
    <p className={`text-xs ${TONOS[tono]} ${className}`}>
      <a
        href={ENLACE_COINGECKO}
        target="_blank"
        rel="noopener noreferrer"
        onClick={abrirFueraDeLaApp}
        className="inline-block rounded py-1 underline underline-offset-2 uv-focus-ring"
      >
        {t('crypto_atribucion_coingecko')}
      </a>
    </p>
  );
};
