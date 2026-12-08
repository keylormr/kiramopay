import { useState, useEffect, useCallback, useRef, lazy, Suspense } from 'react';
import { useApp } from '@/hooks/useApp';
import { useLanguage } from '../../i18n/LanguageContext';
import { Icons } from '../../components/Icons';
import { HelpButton } from '../../components/HelpSheet';
import { BottomSheet } from '../../components/BottomSheet';
import { ConfirmSendSheet } from '../../components/ConfirmSendSheet';
import { AvatarCripto } from '@/components/cripto/AvatarCripto';
import { AtribucionCoinGecko } from '@/components/cripto/AtribucionCoinGecko';
import { EstadoVacio } from '@/components/EstadoVacio';
import { BotonOcultarMontos, Monto } from '@/components/montos/MontoOcultable';
import { rellenar } from '@/utils/planes';
import { MfaChallengeSheet } from '../../components/MfaChallengeSheet';
import { CampoMonto } from '../../components/CampoMonto';
import { QrScannerPanel } from '../../components/QrScannerPanel';
import { getApiLayer, MFA_REQUIRED } from '@/api';
import { CryptoAsset, CryptoTransaction } from '../../types';
import { cryptoPriceService, CryptoPriceData, SIMBOLOS_SIN_FEED } from '@/services/cryptoPrices';
import { useUsdToCrcRate } from '@/hooks/useFxRate';
import { useCryptoPricesWs } from '@/hooks/useCryptoPricesWs';
import { SIMBOLOS_DEL_CATALOGO } from '@/api/catalogoCripto';
import { HojaAlertasDePrecio, useAlertasDePrecio } from './AlertasDePrecio';
import { refreshAccounts, refreshCrypto } from '@/services/dataSync';
import { ACTIVOS_CON_STAKING } from '@/api/repositories/crypto.repository';
import type { CryptoSendPreview } from '@/api/repositories/crypto.repository';
import { formatMoney, type CurrencyCode } from '@/utils/money';
import { estiloDeEstadoCripto, criptoNoSeMovio } from '@/utils/estadoCripto';
import { localeDe } from '@/utils/periodos';
import { llaveYaGastada, mensajeDeErrorCripto, posicionYaNoEsta } from './erroresCripto';
import { leerMovimiento, fechaLegible, MONEDAS_FIAT } from './movimientoCripto';
import { parsearQrKiramo } from '@/utils/qrKiramo';
import { ErrorALaVista } from '@/components/ErrorALaVista';

// La billetera propia trae sus librerias de redes (viem, Breez): se carga solo
// cuando la persona abre su pestana.
const BilleteraPropia = lazy(() => import('./billetera/BilleteraPropia').then(m => ({ default: m.BilleteraPropia })));

// Donde se apoya el aviso de la operacion repetida, medido desde abajo: la
// barra de navegacion (h-16 en App.tsx), la zona segura del aparato y un
// margen. Si la barra cambia, esto cambia con ella.
const SOBRE_LA_BARRA = '4rem + env(safe-area-inset-bottom) + 0.75rem';

// Un activo se puede stakear si esta en el programa del servidor (ETH y SOL).
const tieneStaking = (simbolo: string | undefined) =>
  !!simbolo && Object.prototype.hasOwnProperty.call(ACTIVOS_CON_STAKING, simbolo);

// Las operaciones que se pueden reintentar con la misma llave.
type OperacionCripto = 'buy' | 'sell' | 'send' | 'convert' | 'stake';

// Llave de idempotencia nueva para un intento de cualquiera de ellas.
const nuevaLlave = (operacion: OperacionCripto) =>
  `crypto:${operacion}:${
    typeof crypto !== 'undefined' && 'randomUUID' in crypto
      ? crypto.randomUUID()
      : `${Date.now()}-${Math.random().toString(36).slice(2)}`
  }`;

// Static list of crypto symbols to track
// La union del catalogo del backend (10 monedas con feed real) y las
// stablecoins del modo demo, que cotizan por el simulador.
const CRYPTO_SYMBOLS: string[] = ['BTC', 'ETH', 'USDT', 'USDC', 'SOL', 'ADA', 'DOT', 'AVAX', 'LINK', 'MATIC', 'UNI', 'ATOM'];

// Los simbolos que el backend SI cotiza. Las estables de SIMBOLOS_SIN_FEED no
// pasan por el feed -valen 1 dolar por anclaje-, asi que su presencia no dice
// nada sobre la salud del proveedor y no puede contar como precio recibido.
const SIMBOLOS_CON_FEED: string[] = CRYPTO_SYMBOLS.filter(s => !SIMBOLOS_SIN_FEED.includes(s));

// Falta algun simbolo que el backend deberia cotizar. El criterio viejo era
// "la lista vino vacia", y con una respuesta parcial -el proveedor responde a
// medias o limita por cuota- el punto volvia a verde sin avisar nada.
const faltanPrecios = (recibidos: Iterable<string>): boolean => {
  const presentes = new Set(recibidos);
  return SIMBOLOS_CON_FEED.some(s => !presentes.has(s));
};

// Helper function to format large numbers (safer than calling service method)
const formatLargeNumber = (value: number | string | undefined | null): string => {
  const num = Number(value);
  if (!Number.isFinite(num)) return '-';
  if (num >= 1e12) return `$${(num / 1e12).toFixed(2)}T`;
  if (num >= 1e9) return `$${(num / 1e9).toFixed(2)}B`;
  if (num >= 1e6) return `$${(num / 1e6).toFixed(2)}M`;
  if (num >= 1e3) return `$${(num / 1e3).toFixed(2)}K`;
  return `$${num.toFixed(2)}`;
};

// Mini sparkline: curva suavizada (Catmull-Rom a Bezier) con area
// degradada, en vez de la polilinea quebrada que se veia de juguete.
//
// Sin historial real (backend sin sparkline para el simbolo, o modo demo
// recien arrancando) NO se dibuja una linea: una linea punteada gris se ve
// como un grafico -sugiere una tendencia plana real, o un grafico roto- y
// ninguna de las dos cosas es cierta. Se usa el mismo "—" que el resto de
// esta pantalla ya usa para un dato que no llego (ver SIN_DATO), del mismo
// tamano que el grafico real para que la fila no salte de layout.
//
// El color es la tendencia de LO QUE DIBUJA (ultimo punto contra el primero de
// la serie), no el cambio de 24 h ni la ganancia desde la compra: la curva
// cubre siete dias, y pintarla segun otra cifra dejaba lineas verdes que caian
// y rojas que subian junto a un porcentaje de otro periodo.
const SparklineChart: React.FC<{ data: number[]; color: string; sinDatosLabel: string }> = ({ data, sinDatosLabel }) => {
  // Need at least 2 valid numbers to draw a line
  const validData = Array.isArray(data) ? data.filter(d => typeof d === 'number' && !isNaN(d)) : [];
  const positive = validData.length >= 2 && validData[validData.length - 1] >= validData[0];
  const tono = positive ? '#10B981' : '#EF4444';

  if (validData.length < 2) {
    return (
      <div
        role="img"
        aria-label={sinDatosLabel}
        className="w-20 h-10 shrink-0 flex items-center justify-center uv-text-muted text-lg font-semibold select-none"
      >
        —
      </div>
    );
  }

  const min = Math.min(...validData);
  const max = Math.max(...validData);
  const range = max - min || 1;
  const height = 40;
  const width = 80;
  // Margen vertical para que el trazo no se corte en los extremos.
  const pts = validData.map((value, index) => ({
    x: (index / (validData.length - 1)) * width,
    y: 3 + (1 - (value - min) / range) * (height - 6),
  }));
  let linea = `M ${pts[0].x.toFixed(1)} ${pts[0].y.toFixed(1)}`;
  for (let i = 0; i < pts.length - 1; i++) {
    const p0 = pts[i - 1] || pts[i];
    const p1 = pts[i];
    const p2 = pts[i + 1];
    const p3 = pts[i + 2] || p2;
    linea += ` C ${(p1.x + (p2.x - p0.x) / 6).toFixed(1)} ${(p1.y + (p2.y - p0.y) / 6).toFixed(1)}, ${(p2.x - (p3.x - p1.x) / 6).toFixed(1)} ${(p2.y - (p3.y - p1.y) / 6).toFixed(1)}, ${p2.x.toFixed(1)} ${p2.y.toFixed(1)}`;
  }
  const gradId = `spark-${positive ? 'up' : 'down'}`;

  return (
    // Decorativo: los porcentajes ya se leen en texto junto a la fila: la
    // curva no le agrega informacion a quien usa lector de pantalla.
    <svg width={width} height={height} className="overflow-visible shrink-0" aria-hidden="true">
      <defs>
        <linearGradient id={gradId} x1="0" y1="0" x2="0" y2="1">
          <stop offset="0%" stopColor={tono} stopOpacity="0.25" />
          <stop offset="100%" stopColor={tono} stopOpacity="0" />
        </linearGradient>
      </defs>
      <path d={`${linea} L ${width} ${height} L 0 ${height} Z`} fill={`url(#${gradId})`} />
      <path d={linea} fill="none" stroke={tono} strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
};

interface CryptoViewProps {
  /**
   * La moneda de una alerta de precio tocada (Layout): se abre su detalle. `vez`
   * distingue un pedido de otro por la misma moneda.
   */
  monedaPedida?: { simbolo: string; vez: number } | null;
  /** Avisa que el pedido ya se atendio, para que Layout lo suelte. */
  onMonedaAtendida?: () => void;
}

export const CryptoView: React.FC<CryptoViewProps> = ({ monedaPedida = null, onMonedaAtendida }) => {
  const { state, dispatch } = useApp();
  const { t, language } = useLanguage();
  // Single shared USD->CRC rate (same source as the wallet + balance summary).
  // null: the server has not given one. Every colones figure on this screen then
  // stays out instead of being computed with a made-up rate.
  const crcRate = useUsdToCrcRate();

  // El aviso de la operacion repetida (ver trasOperacionRepetida): null si no
  // hay; si no, si lo del servidor se esta trayendo, si ya llego o si no se
  // pudo traer.
  const [yaHecha, setYaHecha] = useState<null | 'actualizando' | 'al-dia' | 'sin-actualizar'>(null);
  // Numera las repeticiones: la lectura de una vieja que llega tarde no toca
  // el aviso de otra.
  const repeticionRef = useRef(0);
  // Reintentar quita su propio boton: el foco pasa al de cerrar.
  const cerrarAvisoRef = useRef<HTMLButtonElement>(null);
  // Mientras el aviso esta a la vista, la pagina deja su alto mas el de la
  // barra, para que no tape el final de la lista. Se mide: cambia con el
  // idioma, el ancho de la pantalla y el tamano de letra del aparato, y un alto
  // fijo se quedaba corto.
  const avisoRef = useRef<HTMLDivElement>(null);
  const [altoDelAviso, setAltoDelAviso] = useState(0);
  const hayAviso = yaHecha !== null;
  useEffect(() => {
    const tarjeta = avisoRef.current;
    if (!hayAviso || !tarjeta || typeof ResizeObserver === 'undefined') return;
    const observador = new ResizeObserver(() => setAltoDelAviso(tarjeta.offsetHeight));
    observador.observe(tarjeta);
    return () => observador.disconnect();
  }, [hayAviso]);
  type Hoja = 'none' | 'assetDetail' | 'buy' | 'sell' | 'convert' | 'send' | 'receive' | 'stake' | 'txDetail' | 'onramp' | 'alerts';
  const [activeSheet, ponerHoja] = useState<Hoja>('none');
  // Abrir cualquier hoja se lleva el aviso de la operacion repetida: la hoja
  // lo taparia igual, y al cerrarla ya no hablaria de lo ultimo que se hizo.
  const setActiveSheet = (hoja: Hoja) => {
    if (hoja !== 'none') setYaHecha(null);
    ponerHoja(hoja);
  };
  const [selectedAsset, setSelectedAsset] = useState<CryptoAsset | null>(null);
  // Si esta cuenta puede comprar, convertir y hacer staking. null mientras se
  // pregunta: lo que abre una posicion no se ofrece hasta saberlo, para que no
  // aparezca y desaparezca al abrir la pantalla.
  const [comprasAbiertas, setComprasAbiertas] = useState<boolean | null>(null);
  const [selectedTx, setSelectedTx] = useState<CryptoTransaction | null>(null);
  const [activeTab, setActiveTab] = useState<'portfolio' | 'market' | 'staking' | 'propia'>('portfolio');
  const [billeteraPropia, setBilleteraPropia] = useState(false);
  // La disponibilidad de la billetera propia tiene tres respuestas, no dos:
  // abierta, apagada y no se pudo preguntar. Un servidor que responde 500 o no
  // responde no es una billetera apagada (ni abierta): se dice, con reintento.
  const [disponibilidadFallo, setDisponibilidadFallo] = useState(false);
  const [comprobandoDisponibilidad, setComprobandoDisponibilidad] = useState(false);
  const [reintentosDisponibilidad, setReintentosDisponibilidad] = useState(0);

  // Form states
  const [amount, setAmount] = useState('');
  const [isTrading, setIsTrading] = useState(false);
  const [tradeError, setTradeError] = useState('');
  // Que operacion reintentar cuando se verifique el codigo de MFA.
  const [pendingTrade, setPendingTrade] = useState<OperacionCripto | null>(null);
  // Retirar y reclamar viven en la lista de posiciones, fuera de las hojas, asi
  // que necesitan su propio estado de carga y de error.
  const [stakingBusyId, setStakingBusyId] = useState<string | null>(null);
  const [stakingError, setStakingError] = useState('');
  const [showMfa, setShowMfa] = useState(false);
  // A donde se vende: moneda fiat. Es de la hoja de venta.
  const [convertTo, setConvertTo] = useState('CRC');
  // A que cripto se convierte. Antes esta hoja reusaba `convertTo`, que arranca
  // en 'CRC': ninguna opcion del selector coincidia, el <select> mostraba la
  // primera pero el estado seguia siendo 'CRC', y al presionar "Convertir" la
  // pantalla no hacia absolutamente nada. Se elige al abrir la hoja.
  const [convertToAsset, setConvertToAsset] = useState('');
  // Envio a otra persona de KiramoPay. `sendQr` es el contenido crudo del
  // codigo escaneado: quien recibe no se escribe, porque esta cripto no vive
  // en ninguna cadena y no hay direccion a la cual mandarla. `sendPreview` son
  // los numeros que devolvio el servidor —a quien le llega, cuanto le llega y
  // cuanto baja del saldo—; la pantalla no calcula ninguno.
  const [sendQr, setSendQr] = useState('');
  // La respuesta del servidor viaja junto con la pregunta que la produjo. Sin
  // eso, cambiar el monto dejaba en pantalla los numeros del monto anterior
  // hasta que llegara la consulta nueva, y el boton de confirmar seguia
  // habilitado sobre ellos. Se guarda el codigo del rechazo, no el texto:
  // traducirlo aqui ataria el efecto a `t`, que cambia en cada render.
  const [sendPreviewRes, setSendPreviewRes] = useState<{
    monto: number;
    qr: string;
    simbolo: string;
    datos: CryptoSendPreview | null;
    error: string;
  } | null>(null);
  // El rechazo del propio escaner, que no depende de ningun monto.
  const [sendQrError, setSendQrError] = useState<string>('');
  const [showSendConfirm, setShowSendConfirm] = useState(false);

  // Alertas de precio. La lista se lee al montar para que el conteo de la
  // pestana Mercado sea un dato del servidor, y se vuelve a leer al abrir la
  // hoja: el barrido del servidor pudo haber cumplido alguna mientras tanto.
  const alertas = useAlertasDePrecio();
  const [alertaActivo, setAlertaActivo] = useState<string | null>(null);
  const alertasActivas = alertas.cargadas ? alertas.alertas.filter(a => a.status === 'active').length : null;
  const abrirAlertas = (simbolo?: string) => {
    alertas.recargar();
    setAlertaActivo(simbolo ?? null);
    setActiveSheet('alerts');
  };

  // Una alerta de precio tocada abre el detalle de su moneda. Si la lista de
  // activos todavia no llego, se espera; si llego y no la tiene, queda Cripto.
  // Se ajusta al pintar (no en un efecto), como las demas hojas que abren por
  // una propiedad; el efecto solo le avisa a Layout que ya se atendio.
  const [monedaVista, setMonedaVista] = useState<number | null>(null);
  if (monedaPedida && monedaPedida.vez !== monedaVista) {
    const activo = state.crypto.assets.find((a) => a.symbol.toUpperCase() === monedaPedida.simbolo);
    if (activo || state.crypto.assets.length > 0) {
      setMonedaVista(monedaPedida.vez);
      if (activo) {
        setSelectedAsset(activo);
        setActiveSheet('assetDetail');
      }
    }
  }
  useEffect(() => {
    if (monedaPedida && monedaPedida.vez === monedaVista) onMonedaAtendida?.();
  }, [monedaPedida, monedaVista, onMonedaAtendida]);

  // Real-time price states
  const [isLoading, setIsLoading] = useState(true);
  const [lastUpdated, setLastUpdated] = useState<Date | null>(null);
  // El valor se usa: se descartaba con `const [, setPriceError]`, asi que el
  // error se guardaba y nadie podia leerlo. La pantalla no tenia forma de
  // avisar que los precios no llegaron.
  const [priceError, setPriceError] = useState(false);
  const [marketData, setMarketData] = useState<Record<string, CryptoPriceData>>({});

  // La llave de idempotencia del intento en curso, sea cual sea la operacion.
  // Se conserva mientras la persona reintente LA MISMA operacion (tras el
  // desafio de MFA, un corte de red o un 5xx): si el primer intento ya se hizo
  // en el servidor, el reintento devuelve ese mismo movimiento en vez de
  // repetirlo. Cambiar el activo, el monto o la moneda es otra operacion y otra
  // llave.
  const intentoRef = useRef<{ firma: string; llave: string } | null>(null);
  const llaveDelIntento = (operacion: OperacionCripto, firma: string) => {
    const completa = `${operacion}|${firma}`;
    if (intentoRef.current?.firma !== completa) {
      intentoRef.current = { firma: completa, llave: nuevaLlave(operacion) };
    }
    return intentoRef.current.llave;
  };

  // Lo de cripto sale del servidor al abrir la pantalla: tenencias,
  // movimientos y posiciones de staking. La copia local persistida guardaba
  // posiciones con un id inventado que ningun retiro podia usar; esta carga
  // las reemplaza por las reales.
  useEffect(() => {
    refreshCrypto().catch(() => {});
  }, []);

  // Calculate totals
  const totalUsdValue = state.crypto.assets.reduce((acc, asset) =>
    acc + (asset.balance * asset.currentPrice), 0
  );

  const totalCrcValue = crcRate === null ? null : totalUsdValue * crcRate;

  // La ganancia solo se calcula sobre lo que tiene costo conocido. Un activo
  // con costo cero (el que vuelve al saldo desde una posicion de staking sin
  // fila previa) contaba entero como ganancia, y su fila decia "+Infinity%".
  const conCosto = state.crypto.assets.filter(a => a.balance > 0 && a.avgBuyPrice > 0 && a.currentPrice > 0);
  const costoTotal = conCosto.reduce((acc, a) => acc + a.balance * a.avgBuyPrice, 0);
  const totalProfitLoss = conCosto.reduce((acc, a) => acc + a.balance * (a.currentPrice - a.avgBuyPrice), 0);
  const totalProfitLossPercent = costoTotal > 0 ? (totalProfitLoss / costoTotal) * 100 : 0;

  // Assets with balance
  const assetsWithBalance = state.crypto.assets.filter(a => a.balance > 0);

  // Tener saldo y ningun precio no es una cartera que vale cero: es una cartera
  // que no se puede valorar. Mostrar $0.00 ahi es la peor mentira posible en
  // esta pantalla, asi que en ese caso no se muestra un numero.
  //
  // Basta UN activo con saldo sin precio: `totalUsdValue` suma solo los que si
  // tienen precio, y ese subtotal se presenta como el total de la cartera. Con
  // una cartera mixta el numero que se mostraba era falso por lo bajo.
  const sinPrecios = assetsWithBalance.some(a => !(a.currentPrice > 0));

  useEffect(() => {
    let vigente = true;
    void (async () => {
      // Sin respuesta se ofrece igual: quien decide es el servidor, y si esta
      // en pausa lo rechaza con su mensaje.
      let abiertas = true;
      // La billetera propia, al reves: sin respuesta no se ofrece, y la pantalla
      // avisa que no pudo comprobarlo en vez de callar (disponibilidadFallo).
      let propia = false;
      let fallo = false;
      try {
        const res = await getApiLayer().crypto.getAvailability();
        if (res.success && res.data) {
          abiertas = res.data.purchasesActive;
          propia = res.data.selfCustodyActive;
        } else {
          fallo = true;
        }
      } catch {
        // Se queda en abiertas: ver arriba.
        fallo = true;
      }
      if (vigente) {
        setComprasAbiertas(abiertas);
        setBilleteraPropia(propia);
        setDisponibilidadFallo(fallo);
        setComprobandoDisponibilidad(false);
      }
    })();
    return () => { vigente = false; };
  }, [reintentosDisponibilidad]);

  const reintentarDisponibilidad = () => {
    setComprobandoDisponibilidad(true);
    setReintentosDisponibilidad(n => n + 1);
  };

  // Vender no se pausa, pero sin nada que vender tampoco se ofrece.
  const puedeVender = comprasAbiertas !== false || assetsWithBalance.length > 0;

  // Abrir la hoja de conversion elige un destino valido de entrada. Sin esto la
  // hoja arrancaba con un destino que no existia entre sus opciones.
  const openConvertSheet = () => {
    const from = assetsWithBalance[0] || null;
    setSelectedAsset(from);
    setConvertToAsset(state.crypto.assets.find(a => a.symbol !== from?.symbol)?.symbol || '');
    setTradeError('');
    setActiveSheet('convert');
  };

  // Use ref for dispatch to avoid re-creating callbacks on every render
  const dispatchRef = useRef(dispatch);
  useEffect(() => {
    dispatchRef.current = dispatch;
  }, [dispatch]);

  // Ref para leer el ultimo priceHistory real dentro del efecto del
  // WebSocket sin meter marketData en su arreglo de dependencias: ese efecto
  // llama setMarketData al final, asi que declarar marketData como
  // dependencia lo reprogramaria a si mismo en bucle en cada tick.
  const marketDataRef = useRef(marketData);
  useEffect(() => {
    marketDataRef.current = marketData;
  }, [marketData]);

  // Fetch prices from simulated service
  const fetchPrices = useCallback(async () => {
    try {
      const prices = await cryptoPriceService.getPrices(CRYPTO_SYMBOLS);

      // Una respuesta incompleta NO es exito: es lo que devuelve el backend
      // cuando el proveedor lo rechaza (clave mala) o lo limita, porque degrada
      // a una cache que puede estar vacia o a medias y responde 200 igual.
      // Tratarlo como exito es lo que pintaba la pantalla "al dia" sin precios.
      setPriceError(faltanPrecios(prices.filter(p => p.price > 0).map(p => p.symbol)));

      if (prices.length > 0) {
        // Store full market data. Fusionar, NUNCA reemplazar: un sondeo
        // puntual puede traer MENOS simbolos que el anterior (el backend
        // omite uno sin precio real, ver el comentario de getPrices() en
        // cryptoPrices.ts), y reemplazar el mapa entero le borraria a ese
        // simbolo el ultimo priceHistory real conocido -el siguiente tick de
        // WebSocket lo leeria como [] y le comeria el sparkline real, el
        // mismo bug que el comentario de abajo dice haber cerrado.
        const dataMap: Record<string, CryptoPriceData> = {};
        prices.forEach(p => { dataMap[p.symbol] = p; });
        setMarketData(prev => ({ ...prev, ...dataMap }));

        // Update state with new prices. priceHistory viaja en la MISMA
        // respuesta (getPrices ya trae sparkline_7d, ver cryptoPrices.ts): si
        // se omitiera aca, el reductor updatePrices() de crypto.store.ts lo
        // toma como "no hay historial nuevo" y le corta el punto mas viejo al
        // sparkline real para pegarle el precio actual al final -en unos 14 a
        // 42 minutos de sondeo el historial de 7 dias quedaria irreconocible.
        // Antes esto no importaba porque priceHistory siempre llegaba vacio;
        // ahora que trae datos reales hay que propagarlos.
        const updates = prices.map(p => ({
          symbol: p.symbol,
          price: p.price,
          change24h: p.change24h,
          priceHistory: p.priceHistory
        }));
        dispatchRef.current({ type: 'UPDATE_CRYPTO_PRICES', payload: updates });
        setLastUpdated(new Date());
      }
      setIsLoading(false);
    } catch {
      setPriceError(true);
      setIsLoading(false);
    }
  }, []);

  // Initial fetch and periodic updates — runs only once on mount
  useEffect(() => {
    // Schedule initial fetch asynchronously to avoid synchronous setState in effect
    const initialTimer = setTimeout(() => {
      fetchPrices();
    }, 0);

    // Update prices (y su sparkline, propagada en fetchPrices de arriba) cada
    // 5 minutos, pantalla estable con refresco manual disponible. Antes habia
    // un fetchPriceHistories() aparte cada 10 minutos que pedia exactamente
    // el mismo endpoint (/crypto/prices) solo para leer priceHistory: con
    // fetchPrices() ya propagandolo, esa segunda llamada duplicaba trafico e
    // impactos al proveedor (CoinGecko) sin ganar nada nuevo.
    const priceInterval = setInterval(fetchPrices, 300000);

    return () => {
      clearTimeout(initialTimer);
      clearInterval(priceInterval);
    };
  }, [fetchPrices]);

  // Precios en vivo por WebSocket mientras la vista esta abierta. El hook
  // existia sin que nadie lo montara; el canal quedo sano en el PR #103. El
  // sondeo REST de arriba sigue siendo el respaldo (primer pintado y caidas
  // del socket): ambos alimentan el mismo estado, gana el ultimo en llegar.
  const { prices: preciosWs, lastUpdate: preciosWsMomento } = useCryptoPricesWs();
  useEffect(() => {
    const entradas = Object.values(preciosWs).filter(p => p && p.price > 0);
    if (entradas.length === 0) return;
    // Diferido al proximo tick — mismo patron que el fetch inicial — para no
    // disparar setState sincrono dentro del efecto.
    const timer = setTimeout(() => {
      dispatchRef.current({
        type: 'UPDATE_CRYPTO_PRICES',
        // priceHistory: el WebSocket no lo trae (ver el comentario de
        // setMarketData abajo), pero hay que RE-ENVIAR el ultimo real que
        // guardo el sondeo REST -si se omite, updatePrices() de
        // crypto.store.ts lo lee como "sin historial nuevo" y le corta el
        // punto mas viejo al sparkline para pegarle este precio al final. Con
        // un tick cada 5-15s eso se comeria el historial real de 7 dias en
        // minutos (ver el hallazgo original: PR #201).
        payload: entradas.map(p => ({
          symbol: p.symbol,
          price: p.price,
          change24h: p.change_24h,
          priceHistory: marketDataRef.current[p.symbol]?.priceHistory ?? [],
        })),
      });
      setMarketData(prev => {
        const siguiente = { ...prev };
        for (const p of entradas) {
          // El WebSocket ya trae high/low REALES (mismo /coins/markets que el
          // REST); el estimado desde change_24h queda solo como ultimo
          // respaldo si ni el socket ni un sondeo REST previo los trajeron.
          const rango = Math.abs(p.change_24h ?? 0) / 100 + 0.02;
          siguiente[p.symbol] = {
            symbol: p.symbol,
            price: p.price,
            change24h: p.change_24h ?? 0,
            marketCap: p.market_cap ?? prev[p.symbol]?.marketCap ?? 0,
            volume24h: p.volume_24h ?? prev[p.symbol]?.volume24h ?? 0,
            high24h: p.high_24h ?? prev[p.symbol]?.high24h ?? p.price * (1 + rango / 2),
            low24h: p.low_24h ?? prev[p.symbol]?.low24h ?? p.price * (1 - rango / 2),
            lastUpdated: preciosWsMomento ?? new Date().toISOString(),
            // El sparkline no viaja por WebSocket (ver el comentario de
            // high_24h/low_24h arriba): se conserva el ultimo que trajo REST.
            priceHistory: prev[p.symbol]?.priceHistory ?? [],
          };
        }
        return siguiente;
      });
      setLastUpdated(new Date());
      // El socket manda el mapa completo: si trae todo lo que el backend
      // cotiza, los precios volvieron y el aviso ya no corresponde. Sin esto,
      // el punto rojo y el aviso sobrevivian hasta el siguiente sondeo REST
      // -cinco minutos- aunque la pantalla ya estuviera mostrando precios
      // frescos. Una tanda parcial no limpia nada: no prueba que el feed sano.
      if (!faltanPrecios(entradas.map(p => p.symbol))) {
        setPriceError(false);
      }
    }, 0);
    return () => clearTimeout(timer);
  }, [preciosWs, preciosWsMomento]);

  // Un activo que aparece despues del ultimo sondeo (el USDT que vuelve al
  // saldo al retirar una posicion vieja) no tiene precio hasta el siguiente,
  // cinco minutos despues, y mientras tanto el total de la cartera dice "no
  // disponible". Si el ultimo sondeo ya trajo su precio, se le pone ahora.
  useEffect(() => {
    const faltantes = state.crypto.assets.filter(
      a => !(a.currentPrice > 0) && (marketData[a.symbol]?.price ?? 0) > 0,
    );
    if (faltantes.length === 0) return;
    const timer = setTimeout(() => {
      dispatchRef.current({
        type: 'UPDATE_CRYPTO_PRICES',
        payload: faltantes.map(a => ({
          symbol: a.symbol,
          price: marketData[a.symbol].price,
          change24h: marketData[a.symbol].change24h,
          priceHistory: marketData[a.symbol].priceHistory,
        })),
      });
    }, 0);
    return () => clearTimeout(timer);
  }, [state.crypto.assets, marketData]);

  const formatUsd = (value: number) => {
    return new Intl.NumberFormat('en-US', { style: 'currency', currencyDisplay: 'narrowSymbol', currency: 'USD' }).format(value);
  };

  const formatCrc = (value: number) => {
    return new Intl.NumberFormat('en-US', { style: 'currency', currencyDisplay: 'narrowSymbol', currency: 'CRC', maximumFractionDigits: 0 }).format(value);
  };

  // Un monto en colones derivado de un precio en dolares. Por debajo de cien
  // colones los centimos si importan (una unidad de ADA vale unos 300). Sin tipo
  // de cambio del servidor no hay monto en colones: null, y cada lugar que lo
  // muestra se calla en vez de pintar una cifra con una tasa que nadie dio.
  const crcDesdeUsd = (usd: number): string | null => {
    if (crcRate === null) return null;
    const crc = usd * crcRate;
    return crc < 100 ? formatMoney(crc, 'CRC', { decimals: 2 }) : formatCrc(crc);
  };

  // Un monto de un movimiento, con su simbolo si es de una moneda del
  // monedero, o con el simbolo de la cripto si no.
  const formatMonto = (monto: number, activo: string) =>
    MONEDAS_FIAT.has(activo)
      ? formatMoney(monto, activo as CurrencyCode, { decimals: 2 })
      : `${formatCrypto(monto)} ${activo}`;

  // Las monedas del programa de staking, en una frase: "Ethereum (ETH) y Solana (SOL)".
  const activosDeStaking = (() => {
    const nombres = Object.keys(ACTIVOS_CON_STAKING).map((simbolo) => {
      const nombre = state.crypto.assets.find(a => a.symbol === simbolo)?.name;
      return nombre ? `${nombre} (${simbolo})` : simbolo;
    });
    try {
      return new Intl.ListFormat(localeDe(language), { type: 'conjunction' }).format(nombres);
    } catch {
      return nombres.join(', ');
    }
  })();

  // Mismo criterio que el total de arriba, fila por fila: un precio en cero no
  // es "vale cero", es "no lo pudimos traer". Un monto derivado de un precio
  // ausente se muestra como guion; el porcentaje calculado sobre ese precio
  // tampoco significa nada (da -100% o NaN), asi que se omite.
  const SIN_DATO = '—';
  const montoUsd = (value: number, precio: number) => (precio > 0 ? formatUsd(value) : SIN_DATO);

  // Sin precio actual no hay orden que armar: comprar divide por cero, y
  // vender o convertir mandan al servidor un monto en cero. La accion se
  // bloquea y se dice por que, en vez de dejar tocar un boton que miente.
  const sinPrecio = (activo: CryptoAsset | null) => !((activo?.currentPrice ?? 0) > 0);

  // Un precio de las estables lo pone la app (anclado al dolar), no el
  // proveedor: donde solo se ve ese, no se le atribuye a nadie.
  const precioDeMercado = (activo: CryptoAsset | null) =>
    !!activo && !sinPrecio(activo) && !SIMBOLOS_SIN_FEED.includes(activo.symbol);

  // La conversion necesita el precio de las DOS puntas: el origen valora lo que
  // se entrega y el destino dice cuanto se recibe. Faltando cualquiera de los
  // dos no hay cuanto convertir.
  const destinoConversion = state.crypto.assets.find(a => a.symbol === convertToAsset) || null;
  const sinPrecioConversion = sinPrecio(selectedAsset) || sinPrecio(destinoConversion);

  const formatCrypto = (value: number, decimals: number = 6) => {
    const n = Number(value);
    if (!Number.isFinite(n) || n === 0) return '0';
    if (n < 0.000001) return n.toExponential(2);
    return n.toFixed(decimals).replace(/\.?0+$/, '');
  };

  // Un rechazo por llave ya usada quiere decir que un intento anterior de esta
  // misma operacion llego al servidor (y quiza se cobro) con otro precio. La
  // proxima vez es una operacion nueva, y lo que ya ocurrio se trae del
  // servidor para que la persona lo vea antes de repetir. Vale para las cinco
  // operaciones que van con llave: comprar, vender, enviar, convertir y apartar.
  // Lo mismo cuando el apartado de esa llave ya se hizo y despues se retiro: el
  // siguiente toque es un apartado nuevo.
  const trasRechazoDeOperacion = (code: string | undefined) => {
    if (code === 'CRYPTO_PAUSED') setComprasAbiertas(false);
    if (llaveYaGastada(code)) {
      intentoRef.current = null;
      refreshCrypto().catch(() => {});
      refreshAccounts().catch(() => {});
    }
  };

  // Trae del servidor lo que dejo una operacion repetida y dice en el aviso si
  // llego. Como no se anota nada, lo que se ve es lo que se trae: el aviso dice
  // que los saldos estan al dia solo si las dos lecturas llegaron. Si fallan
  // —la misma red que provoco el reintento—, la persona veria la cifra de
  // antes con un aviso que la da por buena, y podria repetir la operacion a
  // mano. Por eso el aviso ofrece reintentar: nada mas trae los saldos solo, y
  // la otra salida era irse de la pantalla y volver.
  const traerTrasRepeticion = () => {
    const esta = ++repeticionRef.current;
    setYaHecha('actualizando');
    Promise.all([
      refreshCrypto().catch(() => false),
      refreshAccounts().catch(() => false),
    ]).then(([cripto, cuentas]) => {
      if (repeticionRef.current !== esta) return;
      // Si la persona ya lo cerro, se queda cerrado.
      setYaHecha((actual) => (actual === null ? null : cripto && cuentas ? 'al-dia' : 'sin-actualizar'));
    });
  };

  // La respuesta repetida: el servidor contesto con una operacion que YA estaba
  // hecha bajo esta llave, sea la que llego tras un corte de red o la misma
  // operacion repetida a proposito. No se anota: seria la fila doble y el saldo
  // contado dos veces hasta la siguiente carga. Se trae lo que hay en el
  // servidor, se avisa, y la llave se suelta: lo siguiente es una operacion
  // nueva.
  const trasOperacionRepetida = () => {
    intentoRef.current = null;
    traerTrasRepeticion();
  };

  // Compra y venta esperan la respuesta del servidor ANTES de tocar el estado
  // local. Antes se despachaba primero y la llamada iba con .catch(() => {}),
  // asi que un rechazo -incluido el de MFA por monto alto- se tragaba en
  // silencio y la pantalla mostraba una operacion que nunca ocurrio.
  const handleBuy = async () => {
    if (!selectedAsset || !amount || isTrading) return;
    const fiatAmount = parseFloat(amount);
    if (!(fiatAmount > 0)) return;
    const cryptoAmount = fiatAmount / selectedAsset.currentPrice;
    const payload = {
      asset: selectedAsset.symbol,
      amount: cryptoAmount,
      price: selectedAsset.currentPrice,
      fromCurrency: 'USD',
      fromAmount: fiatAmount,
    };

    setIsTrading(true);
    setTradeError('');
    setYaHecha(null);
    const res = await getApiLayer().crypto.buy({
      ...payload,
      idempotencyKey: llaveDelIntento('buy', `${payload.asset}|${fiatAmount}|${payload.fromCurrency}`),
    });
    setIsTrading(false);

    if (!res.success || !res.data) {
      if (res.error?.code === MFA_REQUIRED) {
        setPendingTrade('buy');
        setShowMfa(true);
        return;
      }
      trasRechazoDeOperacion(res.error?.code);
      setTradeError(mensajeDeErrorCripto(res.error, t));
      return;
    }

    if (res.data.repetida) {
      trasOperacionRepetida();
      setActiveSheet('none');
      setAmount('');
      return;
    }

    intentoRef.current = null;
    // Se anota la compra que devolvio el servidor, no el estimado de arriba:
    // el liquida con su precio, y el reintento con la misma llave devuelve la
    // compra de aquella vez, con el precio de entonces.
    dispatch({ type: 'BUY_CRYPTO', payload: res.data });
    setActiveSheet('none');
    setAmount('');
  };

  const handleSell = async () => {
    if (!selectedAsset || !amount || isTrading) return;
    const cryptoAmount = parseFloat(amount);
    if (!(cryptoAmount > 0)) return;
    // El servidor liquida con su propia tasa, pero quien vende en colones tiene
    // que ver cuanto recibe antes de confirmar: sin tipo de cambio no se puede.
    if (convertTo === 'CRC' && crcRate === null) return;
    const fiatAmount = cryptoAmount * selectedAsset.currentPrice;
    const payload = {
      asset: selectedAsset.symbol,
      amount: cryptoAmount,
      price: selectedAsset.currentPrice,
      toCurrency: convertTo,
      toAmount: convertTo === 'CRC' && crcRate !== null ? fiatAmount * crcRate : fiatAmount,
    };

    setIsTrading(true);
    setTradeError('');
    setYaHecha(null);
    const res = await getApiLayer().crypto.sell({
      ...payload,
      idempotencyKey: llaveDelIntento('sell', `${payload.asset}|${cryptoAmount}|${payload.toCurrency}`),
    });
    setIsTrading(false);

    if (!res.success || !res.data) {
      if (res.error?.code === MFA_REQUIRED) {
        setPendingTrade('sell');
        setShowMfa(true);
        return;
      }
      trasRechazoDeOperacion(res.error?.code);
      setTradeError(mensajeDeErrorCripto(res.error, t));
      return;
    }

    if (res.data.repetida) {
      trasOperacionRepetida();
      setActiveSheet('none');
      setAmount('');
      return;
    }

    intentoRef.current = null;
    // Lo acreditado es lo que dijo el servidor: en colones aplica SU tipo de
    // cambio, y el de la pantalla es solo el estimado que se mostro.
    dispatch({ type: 'SELL_CRYPTO', payload: res.data });
    setActiveSheet('none');
    setAmount('');
  };

  // Convertir, hacer staking, retirarlo y reclamar rendimiento seguian el patron
  // viejo: despachar primero y llamar al servidor con .catch(() => {}). El
  // rechazo se tragaba y la pantalla mostraba una operacion que no ocurrio. Es
  // el mismo defecto que ya se corrigio en compra y venta.
  const handleConvert = async () => {
    if (!selectedAsset || !amount || !convertToAsset || isTrading) return;
    const fromAmount = parseFloat(amount);
    if (!(fromAmount > 0)) return;
    const toAsset = state.crypto.assets.find(a => a.symbol === convertToAsset);
    if (!toAsset) return;

    const fromUsd = fromAmount * selectedAsset.currentPrice;
    const toAmount = fromUsd / toAsset.currentPrice;
    const payload = {
      fromAsset: selectedAsset.symbol,
      toAsset: convertToAsset,
      fromAmount,
      toAmount,
      price: toAsset.currentPrice,
    };

    setIsTrading(true);
    setTradeError('');
    setYaHecha(null);
    const res = await getApiLayer().crypto.convert({
      ...payload,
      // Sin llave, el reintento tras un corte de red convertia otra vez aunque
      // la primera ya se hubiera hecho. Con la misma llave el servidor devuelve
      // la conversion que ya hizo.
      idempotencyKey: llaveDelIntento('convert', `${payload.fromAsset}|${payload.toAsset}|${fromAmount}`),
    });
    setIsTrading(false);

    if (!res.success || !res.data) {
      trasRechazoDeOperacion(res.error?.code);
      setTradeError(mensajeDeErrorCripto(res.error, t));
      return;
    }

    if (res.data.repetida) {
      trasOperacionRepetida();
      setActiveSheet('none');
      setAmount('');
      return;
    }

    intentoRef.current = null;
    // Lo recibido es lo que calculo el servidor con sus precios.
    dispatch({ type: 'CONVERT_CRYPTO', payload: res.data });
    setActiveSheet('none');
    setAmount('');
  };

  // Cerrar el envio se lleva todo: el codigo escaneado, los numeros del
  // servidor y el rechazo. Si quedaran, al reabrir la hoja apareceria el
  // destinatario de la vez anterior sobre un monto nuevo.
  const cerrarEnvio = () => {
    setShowSendConfirm(false);
    setActiveSheet('none');
    setAmount('');
    setSendQr('');
    setSendPreviewRes(null);
    setSendQrError('');
    setTradeError('');
  };

  // Lo unico que se puede juzgar aqui es si el codigo es de KiramoPay: de quien
  // es, si sigue vigente y si acepta cripto lo sabe el servidor. Un codigo
  // ajeno se rechaza devolviendo false, que deja la camara encendida en vez de
  // congelarla con un error que la persona no causo.
  const aceptarQrDeEnvio = (raw: string): boolean => {
    if (!parsearQrKiramo(raw)) {
      setSendQrError('QR_INVALIDO');
      return false;
    }
    setSendQrError('');
    setSendPreviewRes(null);
    setSendQr(raw.trim());
    return true;
  };

  // Los numeros del envio los da el servidor: a quien le llega el codigo
  // escaneado, cuanto le llega y cuanto baja del saldo con la comision de
  // KiramoPay adentro. La pantalla no deduce ninguno —calcularlos aqui seria
  // volver a la comision inventada— y el boton de confirmar no se habilita
  // hasta que lleguen.
  //
  // Depende del simbolo y no del objeto del activo: ese cambia de identidad en
  // cada tic de precio y dispararia una consulta por tic. Tampoco depende de
  // `t`, que se recrea en cada render; por eso el rechazo se guarda como
  // codigo y se traduce al pintar.
  const simboloEnvio = selectedAsset?.symbol;
  const montoDeEnvio = parseFloat(amount);
  useEffect(() => {
    if (activeSheet !== 'send' || !sendQr || !simboloEnvio) return;
    if (!(montoDeEnvio > 0)) return;

    let vigente = true;
    // Espera corta: sin ella cada tecla del monto seria una consulta.
    const espera = setTimeout(async () => {
      const res = await getApiLayer().crypto.sendPreview({
        asset: simboloEnvio,
        amount: montoDeEnvio,
        qrData: sendQr,
      });
      if (!vigente) return;
      setSendPreviewRes({
        monto: montoDeEnvio,
        qr: sendQr,
        simbolo: simboloEnvio,
        datos: res.success ? (res.data ?? null) : null,
        error: res.success && res.data ? '' : res.error?.code || 'SEND_PREVIEW_FAILED',
      });
    }, 400);

    return () => {
      vigente = false;
      clearTimeout(espera);
    };
  }, [activeSheet, sendQr, simboloEnvio, montoDeEnvio]);

  // Solo vale la respuesta que corresponde a lo que hay escrito ahora. Mientras
  // no llegue, la hoja esta esperando: eso es tener monto y codigo sin respuesta
  // al dia, y no hace falta una bandera aparte que pueda quedar desfasada.
  const respuestaAlDia =
    sendPreviewRes &&
    sendPreviewRes.monto === montoDeEnvio &&
    sendPreviewRes.qr === sendQr &&
    sendPreviewRes.simbolo === simboloEnvio
      ? sendPreviewRes
      : null;
  const sendPreview = respuestaAlDia?.datos ?? null;
  const sendPreviewError = sendQrError || (respuestaAlDia?.error ?? '');
  const sendPreviewLoading = !!sendQr && montoDeEnvio > 0 && !respuestaAlDia;

  // Enviar cripto a otra persona de KiramoPay. Antes esta funcion no hablaba
  // con nadie: descontaba el saldo en el telefono, inventaba una comision de
  // red del 0,01 % y un hash de cadena al azar, y le decia a la persona que su
  // cripto habia salido de forma irreversible. No salia a ningun lado, y la
  // siguiente carga del servidor devolvia el saldo como si nada. Ahora el envio
  // lo hace el servidor y la pantalla espera su respuesta.
  const handleSend = async () => {
    const monto = parseFloat(amount);
    if (!selectedAsset || !sendQr || !(monto > 0) || isTrading) return;
    if (sinPrecio(selectedAsset)) return;

    setIsTrading(true);
    setTradeError('');
    setYaHecha(null);
    const res = await getApiLayer().crypto.send({
      asset: selectedAsset.symbol,
      amount: monto,
      qrData: sendQr,
      price: selectedAsset.currentPrice,
      // La llave sobrevive al desafio de MFA y a un reintento: si el primer
      // intento ya se cobro en el servidor, el segundo devuelve ese mismo
      // envio en vez de enviar dos veces.
      idempotencyKey: llaveDelIntento('send', `${selectedAsset.symbol}|${monto}|${sendQr}`),
    });
    setIsTrading(false);

    if (!res.success) {
      if (res.error?.code === MFA_REQUIRED) {
        setPendingTrade('send');
        setShowMfa(true);
        return;
      }
      trasRechazoDeOperacion(res.error?.code);
      setShowSendConfirm(false);
      setTradeError(mensajeDeErrorCripto(res.error, t));
      return;
    }

    if (res.data?.repetida) {
      trasOperacionRepetida();
      cerrarEnvio();
      return;
    }

    intentoRef.current = null;
    // La comision y el nombre son los que devolvio el servidor en la vista
    // previa que la persona acaba de confirmar, no numeros de la pantalla.
    dispatch({
      type: 'SEND_CRYPTO',
      payload: {
        asset: selectedAsset.symbol,
        amount: monto,
        fee: sendPreview?.fee ?? 0,
        price: selectedAsset.currentPrice,
        counterpartyName: sendPreview?.recipientName ?? '',
      },
    });
    cerrarEnvio();
  };

  const handleStake = async () => {
    if (!selectedAsset || !amount || isTrading) return;
    const stakeAmount = parseFloat(amount);
    if (!(stakeAmount > 0)) return;

    setIsTrading(true);
    setTradeError('');
    setYaHecha(null);
    const pedido = { asset: selectedAsset.symbol, amount: stakeAmount, locked: false };
    const res = await getApiLayer().crypto.stake({
      ...pedido,
      // Igual que al convertir: el reintento del mismo apartado va con la misma
      // llave y el servidor devuelve la posicion que ya abrio.
      idempotencyKey: llaveDelIntento('stake', `${pedido.asset}|${pedido.amount}|${pedido.locked}`),
    });
    setIsTrading(false);

    if (!res.success || !res.data) {
      trasRechazoDeOperacion(res.error?.code);
      setTradeError(mensajeDeErrorCripto(res.error, t));
      return;
    }

    if (res.data.repetida) {
      trasOperacionRepetida();
      setActiveSheet('none');
      setAmount('');
      return;
    }

    intentoRef.current = null;
    // La posicion que se guarda es la que devolvio el servidor, con SU id:
    // es el unico con el que despues se puede retirar.
    dispatch({ type: 'STAKE_CRYPTO', payload: res.data });
    setActiveSheet('none');
    setAmount('');
  };

  const handleUnstake = async (positionId: string) => {
    if (stakingBusyId) return;
    setStakingBusyId(positionId);
    setStakingError('');
    setYaHecha(null);
    const res = await getApiLayer().crypto.unstake(positionId);
    setStakingBusyId(null);

    if (!res.success) {
      setStakingError(mensajeDeErrorCripto(res.error, t));
      // La posicion ya no esta en el servidor: la lista local miente, se trae
      // la real.
      if (posicionYaNoEsta(res.error?.code)) {
        refreshCrypto().catch(() => {});
      }
      return;
    }
    dispatch({ type: 'UNSTAKE_CRYPTO', payload: { positionId } });
  };

  const handleClaimYield = async (positionId: string, earned: number) => {
    if (stakingBusyId) return;
    setStakingBusyId(positionId);
    setStakingError('');
    setYaHecha(null);
    const res = await getApiLayer().crypto.claimYield(positionId);
    setStakingBusyId(null);

    if (!res.success) {
      // El servidor no acredita rendimiento todavia. Antes esto se ignoraba y
      // la pantalla sumaba una ganancia que no existia.
      setStakingError(mensajeDeErrorCripto(res.error, t));
      return;
    }
    dispatch({ type: 'CLAIM_STAKING_YIELD', payload: { positionId, amount: earned } });
  };

  const getTxIcon = (type: CryptoTransaction['type']) => {
    switch (type) {
      case 'buy': return <Icons.ArrowDownLeft size={16} className="text-green-500" />;
      case 'sell': return <Icons.ArrowUpRight size={16} className="text-red-500" />;
      case 'send': return <Icons.Send size={16} className="text-orange-500" />;
      case 'receive': return <Icons.Receive size={16} className="text-green-500" />;
      case 'convert': return <Icons.RefreshCw size={16} className="text-blue-500" />;
      case 'stake': return <Icons.Lock size={16} className="text-purple-500" />;
      case 'unstake': return <Icons.Unlock size={16} className="text-purple-500" />;
      case 'yield': return <Icons.TrendingUp size={16} className="text-green-500" />;
      default: return <Icons.Circle size={16} />;
    }
  };

  const getTxLabel = (type: CryptoTransaction['type']) => {
    const labels: Record<string, string> = {
      buy: t('crypto_tx_buy'), sell: t('crypto_tx_sell'), send: t('crypto_tx_send'), receive: t('crypto_tx_receive'),
      convert: t('crypto_tx_convert'), stake: t('staking'), unstake: t('crypto_tx_unstake'), yield: t('crypto_tx_yield')
    };
    return labels[type] || type;
  };

  // Format time ago
  const formatTimeAgo = (date: Date) => {
    const seconds = Math.floor((new Date().getTime() - date.getTime()) / 1000);
    if (seconds < 60) return t('crypto_just_now');
    if (seconds < 3600) return t('crypto_minutes_ago').replace('{n}', String(Math.floor(seconds / 60)));
    return t('crypto_hours_ago').replace('{n}', String(Math.floor(seconds / 3600)));
  };

  return (
    // Con el aviso a la vista, la pagina deja lugar para que no tape el final
    // de la lista (ver altoDelAviso): la barra mas el aviso miden mas que el
    // pb-24 de siempre.
    // Desde 56rem de ancho (tablet en horizontal, escritorio) la cartera queda
    // a la izquierda y las pestanas con su lista a la derecha, como el Inicio.
    <div
      className="@container/cripto pb-24 pt-4 px-4"
      style={hayAviso ? { paddingBottom: `calc(${SOBRE_LA_BARRA} + ${altoDelAviso}px + 0.75rem)` } : undefined}
    >
      {/* Mientras es una sola columna no pasa de 42rem, como antes de la
          columna ancha: entre 42 y 56rem se estiraba la tarjeta. */}
      <div className="mx-auto flex w-full max-w-2xl flex-col gap-6 @min-[56rem]/cripto:max-w-none @min-[56rem]/cripto:grid @min-[56rem]/cripto:grid-cols-[minmax(0,0.95fr)_minmax(0,1.05fr)] @min-[56rem]/cripto:items-start @min-[56rem]/cripto:gap-8">
      <div className="flex min-w-0 flex-col gap-6">

      {/* Portfolio Header — Unified Vision hero */}
      <section aria-label={t('total_portfolio')} className="kp-encabezado-metal relative overflow-hidden rounded-[28px] p-5 text-[var(--color-text-primary)] dark:text-[var(--color-text-primary-dark)] @min-[56rem]/cripto:p-6">
        <div
          aria-hidden="true"
          className="pointer-events-none absolute -right-16 -top-16 h-56 w-56 rounded-full opacity-50 dark:opacity-100"
          style={{ background: 'radial-gradient(closest-side, rgba(45,123,255,0.30), transparent)' }}
        />
        <div className="relative flex flex-col gap-3 min-[420px]:flex-row min-[420px]:justify-between min-[420px]:items-start mb-4">
          <div className="min-w-0">
            <div className="flex items-center gap-2">
              <p className="text-[13px] text-[var(--color-text-secondary)] dark:text-white/70 whitespace-nowrap">{t('total_portfolio')}</p>
              <div aria-live="polite">
                {isLoading ? (
                  <div className="w-2 h-2 rounded-full bg-[var(--color-warning)] animate-pulse" title={t('crypto_updating')} role="status" aria-label={t('crypto_updating')} />
                ) : priceError ? (
                  <div className="w-2 h-2 rounded-full bg-[var(--color-danger)]" title={t('crypto_prices_unavailable')} role="status" aria-label={t('crypto_prices_unavailable')} />
                ) : (
                  <div className="w-2 h-2 rounded-full bg-[var(--color-success)]" title={t('crypto_prices_updated')} role="status" aria-label={t('crypto_prices_updated')} />
                )}
              </div>
              <BotonOcultarMontos tamano={18} sobreEncabezado className="-my-2" />
            </div>
            {/* El guion no se lee: un lector de pantalla anuncia "raya" o
                nada. Sin el aria-label, quien no ve la pantalla escucha un
                total mudo y no se entera de que el valor no esta disponible.
                Por lo mismo el subtitulo desaparece en vez de quedar en un
                espacio en blanco, que no dice nada a nadie. */}
            <h1
              className="kp-num mt-1 text-[34px] font-semibold leading-tight tracking-[-0.035em] tabular-nums"
              aria-label={sinPrecios ? t('crypto_value_unavailable') : undefined}
            >
              {sinPrecios ? SIN_DATO : <Monto puntos="••••••">{formatUsd(totalUsdValue)}</Monto>}
            </h1>
            {!sinPrecios && (
              <p className="text-[var(--color-text-secondary)] dark:text-white/70 text-sm mt-1 tabular-nums">
                {totalCrcValue === null ? t('crypto_crc_unavailable') : <Monto>{formatCrc(totalCrcValue)}</Monto>}
              </p>
            )}
          </div>
          <div className="min-[420px]:text-right shrink-0">
            {/* Sin precios, la ganancia se calcula contra cero y sale una
                perdida enorme que nadie tuvo: es la mentira mas cara de esta
                pantalla, peor que el total. Se muestra neutra. */}
            <div className={`inline-block px-3 py-1.5 rounded-full text-sm font-semibold backdrop-blur-sm border tabular-nums ${sinPrecios ? 'bg-[var(--color-surface-2)] border-[var(--color-border)] text-[var(--color-text-secondary)] dark:bg-white/15 dark:border-white/25 dark:text-white' : totalProfitLoss >= 0 ? 'bg-[var(--color-success-soft)] border-[var(--color-success)]/40 text-[var(--color-success-strong)] dark:bg-[var(--color-success)]/25 dark:text-white' : 'bg-[var(--color-danger-soft)] border-[var(--color-danger)]/40 text-[var(--color-danger-strong)] dark:bg-[var(--color-danger)]/25 dark:text-white'}`}>
              {sinPrecios ? SIN_DATO : <Monto>{`${totalProfitLoss >= 0 ? '+' : ''}${formatUsd(totalProfitLoss)} (${totalProfitLossPercent.toFixed(2)}%)`}</Monto>}
            </div>
            {/* La ganancia o perdida de la pastilla es contra lo que se pago al
                comprar; sin precios no hay cifra y tampoco rotulo. */}
            {!sinPrecios && (
              <p className="text-[10px] text-[var(--color-text-secondary)] dark:text-white/70 mt-1">{t('crypto_since_purchase')}</p>
            )}
            {lastUpdated && (
              <button
                onClick={() => { setIsLoading(true); fetchPrices(); }}
                aria-label={t('crypto_refresh_prices')}
                className="flex items-center gap-1 mt-2 text-xs text-[var(--color-text-secondary)] dark:text-white/70 hover:text-[var(--color-text-primary)] dark:hover:text-white transition-colors min-[420px]:ml-auto"
              >
                <Icons.RefreshCw size={12} className={isLoading ? 'animate-spin' : ''} />
                {formatTimeAgo(lastUpdated)}
              </button>
            )}
          </div>
        </div>

        {priceError && (
          <div
            role="status"
            className="relative mt-4 flex gap-2.5 rounded-xl bg-[var(--color-surface-2)] border-[var(--color-border)] dark:bg-white/15 backdrop-blur-sm border dark:border-white/25 p-3"
          >
            <Icons.AlertTriangle size={16} className="shrink-0 mt-0.5" aria-hidden="true" />
            <div className="min-w-0">
              <p className="text-sm font-bold">{t('crypto_prices_unavailable')}</p>
              <p className="text-xs text-[var(--color-text-secondary)] dark:text-white/80 mt-0.5">{t('crypto_prices_unavailable_hint')}</p>
            </div>
          </div>
        )}

        {/* Quick Actions */}
        {puedeVender && (
        <div className="relative flex gap-2 mt-4">
          {comprasAbiertas === true && (
          <button
            onClick={() => { setSelectedAsset(state.crypto.assets.find(a => a.symbol === 'BTC') || null); setActiveSheet('buy'); }}
            className="kp-toque kp-foco flex-1 min-w-0 kp-encabezado-accion py-2.5 px-1 rounded-xl text-sm font-semibold flex flex-col min-[420px]:flex-row items-center justify-center gap-1 min-[420px]:gap-2"
          >
            <Icons.Plus size={16} /> {t('buy')}
          </button>
          )}
          <button
            onClick={() => { setSelectedAsset(assetsWithBalance[0] || null); setActiveSheet('sell'); }}
            className="kp-toque kp-foco flex-1 min-w-0 kp-encabezado-accion py-2.5 px-1 rounded-xl text-sm font-semibold flex flex-col min-[420px]:flex-row items-center justify-center gap-1 min-[420px]:gap-2"
          >
            <Icons.Minus size={16} /> {t('sell')}
          </button>
          {comprasAbiertas === true && (
          <button
            onClick={openConvertSheet}
            className="kp-toque kp-foco flex-1 min-w-0 kp-encabezado-accion py-2.5 px-1 rounded-xl text-sm font-semibold flex flex-col min-[420px]:flex-row items-center justify-center gap-1 min-[420px]:gap-2"
          >
            <Icons.RefreshCw size={16} /> {t('convert')}
          </button>
          )}
        </div>
        )}

        {/* Vale para toda la pagina: el total de aqui y las listas de abajo. */}
        <AtribucionCoinGecko tono="encabezado" className="relative mt-3 text-center" />
      </section>
      </div>

      <div className="flex min-w-0 flex-col gap-6">
      {comprasAbiertas === false && (
        <div role="status" className="uv-surface-2 rounded-2xl p-4 space-y-1">
          <p className="font-bold uv-text-primary text-sm">{t('crypto_pausa_titulo')}</p>
          <p className="text-sm uv-text-secondary">{t('crypto_pausa_cuerpo')}</p>
        </div>
      )}

      {disponibilidadFallo && (
        <div role="status" className="uv-surface-2 flex items-center gap-3 rounded-2xl p-4">
          <p className="min-w-0 flex-1 text-sm uv-text-secondary">{t('bp_disponibilidad_error')}</p>
          <button
            type="button"
            className="kp-toque kp-foco rounded-xl bg-[var(--color-primary-fill)] px-4 py-2 text-sm font-semibold text-white disabled:opacity-50"
            disabled={comprobandoDisponibilidad}
            onClick={reintentarDisponibilidad}
          >
            {t('error_retry')}
          </button>
        </div>
      )}

      {/* Tabs */}
      <div className="flex bg-[var(--color-surface-muted)] dark:bg-[var(--color-surface-muted-dark)] rounded-xl p-1">
        {(billeteraPropia ? (['portfolio', 'propia', 'market', 'staking'] as const) : (['portfolio', 'market', 'staking'] as const)).map(tab => (
          <button
            key={tab}
            onClick={() => setActiveTab(tab)}
            className={`flex-1 py-2 rounded-lg text-sm font-bold transition-all ${activeTab === tab ? 'uv-surface-1 uv-shadow-soft uv-text-primary' : 'uv-text-muted hover:uv-text-secondary'}`}
          >
            {tab === 'portfolio' ? t('crypto_my_portfolio') : tab === 'propia' ? t('bp_tab') : tab === 'market' ? t('market') : t('staking')}
          </button>
        ))}
      </div>

      {activeTab === 'propia' && billeteraPropia && (
        <Suspense fallback={<p className="p-4 text-sm uv-text-muted">{t('loading')}</p>}>
          {/* Una cuenta distinta es otra billetera: nada de la anterior queda montado. */}
          <BilleteraPropia key={state.user?.id ?? ''} />
        </Suspense>
      )}

      {/* Portfolio Tab */}
      {activeTab === 'portfolio' && (
        <div className="space-y-4">
          <h3 className="text-lg font-bold text-slate-800 dark:text-white">{t('my_assets')}</h3>

          {assetsWithBalance.length === 0 ? (
            <div className="uv-surface-1 rounded-[20px] border border-[var(--color-border)] dark:border-[var(--color-border-dark)]">
              <EstadoVacio ilustracion="sinCripto" titulo={t('no_crypto_yet')}>
                {comprasAbiertas === true && (
                <button
                  onClick={() => { setSelectedAsset(state.crypto.assets[0]); setActiveSheet('buy'); }}
                  className="kp-toque kp-foco h-12 rounded-[16px] bg-[var(--color-primary-fill)] px-6 font-semibold text-white hover:bg-[var(--color-primary-hover)]"
                >
                  {t('buy_crypto')}
                </button>
                )}
              </EstadoVacio>
            </div>
          ) : (
            <div className="space-y-3">
              {assetsWithBalance.map(asset => {
                const value = asset.balance * asset.currentPrice;
                const profitLoss = (asset.currentPrice - asset.avgBuyPrice) * asset.balance;
                const profitLossPercent = ((asset.currentPrice - asset.avgBuyPrice) / asset.avgBuyPrice) * 100;

                return (
                  <button
                    key={asset.id}
                    onClick={() => { setSelectedAsset(asset); setActiveSheet('assetDetail'); }}
                    className="w-full uv-surface-1 rounded-2xl p-4 border border-[var(--color-border)] dark:border-[var(--color-border-dark)] flex items-center gap-4 hover:shadow-md transition-all"
                  >
                    <AvatarCripto simbolo={asset.symbol} color={asset.color} icono={asset.icon} tamano={48} />
                    <div className="flex-1 min-w-0 text-left">
                      {/* El nombre es lo que identifica al activo: se muestra
                          completo ("Ether..." no dice nada). Si el nombre y el
                          precio no caben juntos, el precio baja de linea; si el
                          nombre solo no cabe, pasa a una segunda linea. */}
                      <div className="flex flex-wrap justify-between items-center gap-x-2 gap-y-0.5">
                        <span className="min-w-0 break-words font-bold uv-text-primary">{asset.name}</span>
                        <span className="ml-auto font-semibold uv-text-primary shrink-0 whitespace-nowrap tabular-nums"><Monto>{montoUsd(value, asset.currentPrice)}</Monto></span>
                      </div>
                      <div className="flex flex-wrap justify-between items-center gap-x-2 gap-y-0.5 mt-1">
                        <span className="min-w-0 break-words text-sm uv-text-secondary"><Monto>{formatCrypto(asset.balance)} {asset.symbol}</Monto></span>
                        {/* Ganancia o perdida desde la compra, no el cambio de
                            24 h ni la tendencia de la curva: se rotula para
                            que no se lean como la misma cifra. */}
                        {asset.currentPrice > 0 && asset.avgBuyPrice > 0 && (
                          <span className="flex flex-col items-end leading-tight">
                            <span className={`text-sm font-medium ${profitLoss >= 0 ? 'text-green-500' : 'text-red-500'}`}>
                              {profitLoss >= 0 ? '+' : ''}{profitLossPercent.toFixed(2)}%
                            </span>
                            <span className="text-[10px] uv-text-muted">{t('crypto_since_purchase')}</span>
                          </span>
                        )}
                      </div>
                    </div>
                    <SparklineChart data={asset.priceHistory} color={asset.color} sinDatosLabel={t('crypto_sparkline_sin_datos')} />
                  </button>
                );
              })}
            </div>
          )}

          {/* Recent Transactions */}
          {state.crypto.transactions.length > 0 && (
            <>
              <h3 className="text-lg font-bold text-slate-800 dark:text-white mt-6">{t('recent_crypto_tx')}</h3>
              <div className="uv-surface-1 rounded-2xl border border-[var(--color-border)] dark:border-[var(--color-border-dark)] divide-y divide-[var(--color-border)] dark:divide-[var(--color-border-dark)]">
                {state.crypto.transactions.slice(0, 5).map(tx => {
                  // Que entra y que sale depende del tipo: en una compra lo
                  // que sale es el fiat, no la cripto.
                  const { principal, contraparte } = leerMovimiento(tx);
                  const valorUsd = (tx.priceCurrency ?? 'USD') === 'USD' && tx.price > 0
                    ? formatUsd(principal.monto * tx.price)
                    : '';
                  // Lo que no esta completado lo dice la fila: una compra que
                  // fallo se veia igual que una hecha, con la cripto en verde.
                  const estado = tx.status === 'completed' ? null : estiloDeEstadoCripto(tx);
                  const IconoEstado = estado?.icon;
                  const tachado = criptoNoSeMovio(tx);
                  return (
                    <button
                      key={tx.id}
                      onClick={() => { setSelectedTx(tx); setActiveSheet('txDetail'); }}
                      className="w-full flex items-center gap-3 p-4 hover:bg-[var(--color-surface-2)] dark:hover:bg-[var(--color-surface-2-dark)] transition-colors"
                    >
                      <div className="w-10 h-10 shrink-0 rounded-full bg-[var(--color-surface-muted)] dark:bg-[var(--color-surface-muted-dark)] flex items-center justify-center">
                        {getTxIcon(tx.type)}
                      </div>
                      <div className="flex-1 min-w-0 text-left">
                        <div className="font-bold text-sm uv-text-primary break-words">
                          {getTxLabel(tx.type)} {tx.fromAsset}{tx.toAsset ? ` → ${tx.toAsset}` : ''}
                        </div>
                        <div className="text-xs text-gray-500">{fechaLegible(tx.date, language, t('crypto_just_now'))}</div>
                        {estado && IconoEstado && (
                          <span className={`mt-1 text-[10px] font-bold px-1.5 py-0.5 rounded-md inline-flex items-center gap-0.5 ${estado.chip}`}>
                            <IconoEstado size={10} aria-hidden="true" />
                            {t(estado.clave)}
                          </span>
                        )}
                      </div>
                      <div className="text-right shrink-0">
                        <div className={`font-bold text-sm tabular-nums ${
                          tachado ? 'uv-text-muted line-through' : principal.entra ? 'text-green-500' : 'uv-text-primary'
                        }`}>
                          <Monto>{principal.entra ? '+' : '-'}{formatCrypto(principal.monto)} {principal.activo}</Monto>
                        </div>
                        <div className={`text-xs text-gray-500 tabular-nums ${tachado ? 'line-through' : ''}`}>
                          <Monto>
                            {contraparte
                              ? `${contraparte.entra ? '+' : '-'}${formatMonto(contraparte.monto, contraparte.activo)}`
                              : valorUsd}
                          </Monto>
                        </div>
                      </div>
                    </button>
                  );
                })}
              </div>
            </>
          )}
        </div>
      )}

      {/* Market Tab */}
      {activeTab === 'market' && (
        <div className="space-y-3">
          <div className="flex justify-between items-center gap-3">
            <h3 className="text-lg font-bold text-slate-800 dark:text-white min-w-0 truncate">{t('crypto_market_live')}</h3>
            <div className="flex items-center gap-4 shrink-0">
              <button
                onClick={() => abrirAlertas()}
                aria-label={alertasActivas !== null ? t('crypto_alerts_open_aria').replace('{n}', String(alertasActivas)) : t('crypto_alerts_title')}
                className="flex items-center gap-1 text-sm font-bold text-[var(--color-primary)] dark:text-[var(--color-primary-light)] min-h-11"
              >
                <Icons.Bell size={14} aria-hidden="true" />
                {t('crypto_alerts_open')}
                {alertasActivas !== null && alertasActivas > 0 && (
                  <span aria-hidden="true" className="ml-0.5 min-w-5 h-5 px-1.5 rounded-full bg-[var(--color-primary-fill)] text-white text-xs leading-5 text-center tabular-nums">
                    {alertasActivas}
                  </span>
                )}
              </button>
              <button
                onClick={() => { setIsLoading(true); fetchPrices(); }}
                aria-label={t('crypto_refresh_prices')}
                className="flex items-center gap-1 text-sm text-[var(--color-primary)] dark:text-[var(--color-primary-light)] min-h-11"
              >
                <Icons.RefreshCw size={14} className={isLoading ? 'animate-spin' : ''} />
                {t('crypto_refresh')}
              </button>
            </div>
          </div>

          {(
            state.crypto.assets.map(asset => {
              const mktData = marketData[asset.symbol];
              return (
                <button
                  key={asset.id}
                  onClick={() => { setSelectedAsset(asset); setActiveSheet('assetDetail'); }}
                  className="w-full uv-surface-1 rounded-2xl p-4 border border-[var(--color-border)] dark:border-[var(--color-border-dark)] hover:shadow-md transition-all"
                >
                  <div className="flex items-center gap-4">
                    <AvatarCripto simbolo={asset.symbol} color={asset.color} icono={asset.icon} tamano={48} />
                    <div className="flex-1 text-left">
                      <div className="flex justify-between items-center">
                        <span className="font-bold uv-text-primary">{asset.name}</span>
                        <span className="font-bold uv-text-primary">{montoUsd(asset.currentPrice, asset.currentPrice)}</span>
                      </div>
                      <div className="flex justify-between items-center gap-2 mt-1">
                        {/* El precio de una unidad tambien en colones: la
                            cartera ya se muestra asi arriba, y cada moneda no. */}
                        <span className="text-sm text-gray-500 tabular-nums truncate min-w-0">
                          {asset.symbol}
                          {asset.currentPrice > 0 && crcDesdeUsd(asset.currentPrice) !== null && <> · ≈ {crcDesdeUsd(asset.currentPrice)}</>}
                        </span>
                        {asset.currentPrice > 0 && (
                          <span className="flex flex-col items-end leading-tight">
                            <span className={`text-sm font-medium ${asset.priceChange24h >= 0 ? 'text-green-500' : 'text-red-500'}`}>
                              {asset.priceChange24h >= 0 ? '+' : ''}{asset.priceChange24h.toFixed(2)}%
                            </span>
                            {/* La curva de al lado dibuja siete dias y tiene su
                                propio color: este es solo el cambio del dia. */}
                            <span className="text-[10px] uv-text-muted">{t('crypto_change_24h')}</span>
                          </span>
                        )}
                      </div>
                      {mktData && mktData.marketCap > 0 && (
                        <div className="flex gap-4 mt-2 text-xs text-gray-400">
                          <span>{t('crypto_market_cap_short')}: {formatLargeNumber(mktData.marketCap)}</span>
                          <span>{t('crypto_volume_short')}: {formatLargeNumber(mktData.volume24h)}</span>
                        </div>
                      )}
                    </div>
                    <SparklineChart data={asset.priceHistory} color={asset.color} sinDatosLabel={t('crypto_sparkline_sin_datos')} />
                  </div>
                </button>
              );
            })
          )}
        </div>
      )}

      {/* Staking Tab */}
      {activeTab === 'staking' && (
        <div className="space-y-4">
          <div className="flex items-center justify-between">
            <h3 className="text-lg font-bold text-slate-800 dark:text-white">{t('crypto_staking_positions')}</h3>
            <HelpButton topic="staking" />
          </div>

          {state.crypto.stakingPositions.length === 0 ? (
            <div className="uv-surface-1 rounded-2xl p-8 text-center border border-[var(--color-border)] dark:border-[var(--color-border-dark)]">
              <div className="w-16 h-16 bg-purple-100 dark:bg-purple-900/30 rounded-full flex items-center justify-center mx-auto mb-4">
                <Icons.Percent size={28} className="text-purple-500" />
              </div>
              {comprasAbiertas !== true ? (
                <p className="text-gray-500">{t('crypto_staking_vacio')}</p>
              ) : (
              <>
              <p className="text-gray-500 mb-2">{t('earn_passive')}</p>
              <p className="text-sm text-gray-400 mb-2">{t('crypto_staking_sin_rendimiento')}</p>
              {/* Que se puede stakear, dicho antes de tocar el boton: con
                  saldo solo en BTC el boton no tiene a donde llevar. */}
              <p className="text-sm text-gray-500 mb-4">
                {t('crypto_staking_program_assets').replace('{assets}', activosDeStaking)}
              </p>
              <button
                onClick={() => { setSelectedAsset(assetsWithBalance.find(a => tieneStaking(a.symbol)) || null); setTradeError(''); setActiveSheet('stake'); }}
                className="bg-purple-600 text-white px-6 py-2 rounded-xl font-bold disabled:opacity-50"
                disabled={!assetsWithBalance.some(a => tieneStaking(a.symbol))}
              >
                {t('start_staking')}
              </button>
              </>
              )}
            </div>
          ) : (
            <div className="space-y-3">
              {stakingError && (
                <p className="text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-sm text-center" aria-live="polite">
                  {stakingError}
                </p>
              )}
              {state.crypto.stakingPositions.map(position => {
                const asset = state.crypto.assets.find(a => a.symbol === position.asset);
                // El `|| 0` convierte "no hay precio" en "vale cero dolares", y
                // asi se imprimia: mismo criterio que el resto de la pantalla.
                const precioPosicion = asset?.currentPrice ?? 0;
                const valueUsd = position.amount * precioPosicion;
                const earnedUsd = position.earned * precioPosicion;

                return (
                  <div key={position.id} className="uv-surface-1 rounded-2xl p-4 border border-[var(--color-border)] dark:border-[var(--color-border-dark)]">
                    <div className="flex items-center gap-4 mb-3">
                      <AvatarCripto simbolo={position.asset} color={asset?.color} icono={asset?.icon} tamano={40} />
                      <div className="flex-1 min-w-0">
                        <div className="flex flex-wrap justify-between items-center gap-x-2 gap-y-1">
                          <span className="min-w-0 break-words font-bold uv-text-primary">{position.asset} {t('staking')}</span>
                          {/* Una tasa en verde anunciaba un rendimiento que el
                              servidor no acredita: el ganado se queda en cero. */}
                          <span className="shrink-0 rounded-full px-2 py-0.5 text-xs font-semibold uv-surface-2 uv-text-secondary">
                            {t('crypto_staking_no_yield')}
                          </span>
                        </div>
                        <div className="text-sm text-gray-500">{t('crypto_since')} {fechaLegible(position.startDate, language, '')}</div>
                      </div>
                    </div>

                    <div className="grid grid-cols-2 gap-4 uv-surface-2 rounded-xl p-3">
                      <div>
                        <p className="text-xs text-gray-500">{t('crypto_staked')}</p>
                        <p className="font-bold uv-text-primary"><Monto>{formatCrypto(position.amount)} {position.asset}</Monto></p>
                        <p className="text-xs text-gray-500"><Monto>{montoUsd(valueUsd, precioPosicion)}</Monto></p>
                      </div>
                      <div>
                        <p className="text-xs text-gray-500">{t('earned')}</p>
                        <p className="font-bold text-green-500"><Monto>{formatCrypto(position.earned)} {position.asset}</Monto></p>
                        <p className="text-xs text-gray-500"><Monto>{montoUsd(earnedUsd, precioPosicion)}</Monto></p>
                      </div>
                    </div>

                    <div className="flex gap-2 mt-3">
                      {position.earned > 0 && (
                        <button
                          onClick={() => handleClaimYield(position.id, position.earned)}
                          disabled={stakingBusyId === position.id}
                          className="flex-1 bg-green-500 text-white py-2 rounded-xl text-sm font-bold disabled:opacity-50"
                        >
                          {t('claim')}
                        </button>
                      )}
                      {!position.locked && (
                        <button
                          onClick={() => handleUnstake(position.id)}
                          disabled={stakingBusyId === position.id}
                          className="flex-1 border border-[var(--color-border)] dark:border-[var(--color-border-dark)] uv-text-primary py-2 rounded-xl text-sm font-bold disabled:opacity-50"
                        >
                          {t('crypto_withdraw')}
                        </button>
                      )}
                      {position.locked && (
                        <div className="flex-1 flex items-center justify-center gap-2 text-sm text-gray-500">
                          <Icons.Lock size={14} />
                          {t('locked')} {position.lockPeriodDays} {t('crypto_days')}
                        </div>
                      )}
                    </div>
                  </div>
                );
              })}
            </div>
          )}
        </div>
      )}

      </div>
      </div>

      {/* ===== Bottom Sheets ===== */}

      {/* Asset Detail Sheet */}
      {selectedAsset && (
        <BottomSheet
          isOpen={activeSheet === 'assetDetail'}
          onClose={() => setActiveSheet('none')}
          title={selectedAsset.name}
        >
          <div className="space-y-4">
            {/* Precio actual + cambio 24h, compacto en una fila */}
            <div className="flex items-center gap-3">
              <AvatarCripto simbolo={selectedAsset.symbol} color={selectedAsset.color} icono={selectedAsset.icon} tamano={48} />
              <div className="min-w-0">
                <div className="text-2xl font-black uv-text-primary leading-tight tabular-nums">{montoUsd(selectedAsset.currentPrice, selectedAsset.currentPrice)}</div>
                {selectedAsset.currentPrice > 0 ? (
                  <div className="text-sm font-medium tabular-nums">
                    {crcDesdeUsd(selectedAsset.currentPrice) !== null && (
                      <span className="uv-text-secondary">≈ {crcDesdeUsd(selectedAsset.currentPrice)}</span>
                    )}
                    <span className={`ml-2 ${selectedAsset.priceChange24h >= 0 ? 'text-green-500' : 'text-red-500'}`}>
                      {selectedAsset.priceChange24h >= 0 ? '▲' : '▼'} {Math.abs(selectedAsset.priceChange24h).toFixed(2)}% (24h)
                    </span>
                  </div>
                ) : (
                  <div className="text-sm font-medium uv-text-muted">{t('crypto_prices_unavailable')}</div>
                )}
              </div>
            </div>

            {/* Tu tenencia — lo primero y lo mas claro: cuanto tenes y cuanto
                vale, con la ganancia/perdida en una linea sin ambiguedad. */}
            {selectedAsset.balance > 0 ? (() => {
              const valorActual = selectedAsset.balance * selectedAsset.currentPrice;
              const pnl = selectedAsset.balance * (selectedAsset.currentPrice - selectedAsset.avgBuyPrice);
              const pnlPct = selectedAsset.avgBuyPrice > 0
                ? ((selectedAsset.currentPrice - selectedAsset.avgBuyPrice) / selectedAsset.avgBuyPrice) * 100
                : 0;
              const gano = pnl >= 0;
              return (
                <div className="rounded-2xl p-4 bg-[var(--color-primary-soft)]">
                  <p className="text-xs uv-text-secondary">{t('crypto_holding_title')}</p>
                  {/* La tenencia respeta el ojo, como la lista de la que se
                      abrio; el precio promedio es un precio, no lo que tenes. */}
                  <p className="text-2xl font-black uv-text-primary leading-tight mt-1">
                    <Monto>{formatCrypto(selectedAsset.balance)} {selectedAsset.symbol}</Monto>
                  </p>
                  <p className="text-lg font-semibold uv-text-primary tabular-nums">
                    <Monto>
                      ≈ {montoUsd(valorActual, selectedAsset.currentPrice)}
                      {selectedAsset.currentPrice > 0 && crcDesdeUsd(valorActual) !== null && (
                        <span className="ml-2 text-sm font-medium uv-text-secondary">{crcDesdeUsd(valorActual)}</span>
                      )}
                    </Monto>
                  </p>
                  <div className="flex items-center justify-between mt-3 pt-3 border-t border-[var(--color-border)]/30">
                    <span className="text-sm uv-text-secondary">{t('crypto_pnl')}</span>
                    {selectedAsset.currentPrice > 0 && selectedAsset.avgBuyPrice > 0 ? (
                      <span className={`text-sm font-bold ${gano ? 'text-green-500' : 'text-red-500'}`}>
                        <Monto>{gano ? '▲' : '▼'} {formatUsd(Math.abs(pnl))}</Monto> ({gano ? '+' : ''}{pnlPct.toFixed(2)}%)
                      </span>
                    ) : (
                      <span className="text-sm font-bold uv-text-muted">{SIN_DATO}</span>
                    )}
                  </div>
                  <p className="text-xs uv-text-muted mt-1">
                    {t('crypto_avg_price')}: {selectedAsset.avgBuyPrice > 0 ? formatUsd(selectedAsset.avgBuyPrice) : SIN_DATO}
                  </p>
                </div>
              );
            })() : (
              <div className="rounded-2xl p-4 bg-[var(--color-primary-soft)] text-center">
                <p className="text-sm uv-text-secondary">{t('crypto_no_holdings')}</p>
              </div>
            )}

            {/* Datos de mercado, compactos: una fila para no tapar la tenencia */}
            {marketData[selectedAsset.symbol] && marketData[selectedAsset.symbol].marketCap > 0 && (
              <div className="grid grid-cols-4 gap-2">
                <div className="uv-surface-2 rounded-lg px-2 py-2 text-center">
                  <p className="text-[10px] text-gray-500 leading-tight">{t('crypto_market_cap_short')}</p>
                  <p className="text-xs font-bold uv-text-primary truncate">{formatLargeNumber(marketData[selectedAsset.symbol].marketCap)}</p>
                </div>
                <div className="uv-surface-2 rounded-lg px-2 py-2 text-center">
                  <p className="text-[10px] text-gray-500 leading-tight">{t('crypto_volume_24h')}</p>
                  <p className="text-xs font-bold uv-text-primary truncate">{formatLargeNumber(marketData[selectedAsset.symbol].volume24h)}</p>
                </div>
                <div className="uv-surface-2 rounded-lg px-2 py-2 text-center">
                  <p className="text-[10px] text-gray-500 leading-tight">{t('crypto_high_24h')}</p>
                  <p className="text-xs font-bold text-green-500 truncate">{formatLargeNumber(marketData[selectedAsset.symbol].high24h || 0)}</p>
                </div>
                <div className="uv-surface-2 rounded-lg px-2 py-2 text-center">
                  <p className="text-[10px] text-gray-500 leading-tight">{t('crypto_low_24h')}</p>
                  <p className="text-xs font-bold text-red-500 truncate">{formatLargeNumber(marketData[selectedAsset.symbol].low24h || 0)}</p>
                </div>
              </div>
            )}

            {precioDeMercado(selectedAsset) && <AtribucionCoinGecko className="text-center" />}

            <div className="grid grid-cols-2 gap-3">
              {comprasAbiertas === true && (
              <button
                onClick={() => setActiveSheet('buy')}
                className="bg-green-500 text-white py-3 rounded-xl font-bold flex items-center justify-center gap-2"
              >
                <Icons.Plus size={18} /> {t('buy')}
              </button>
              )}
              <button
                onClick={() => setActiveSheet('sell')}
                disabled={selectedAsset.balance === 0}
                className={`${comprasAbiertas === true ? '' : 'col-span-2 '}bg-red-500 text-white py-3 rounded-xl font-bold flex items-center justify-center gap-2 disabled:opacity-50`}
              >
                <Icons.Minus size={18} /> {t('sell')}
              </button>
              <button
                onClick={() => {
                  // La hoja arranca en el escaneo, sin nada de un envio anterior.
                  setSendQr('');
                  setSendPreviewRes(null);
                  setSendQrError('');
                  setAmount('');
                  setTradeError('');
                  setActiveSheet('send');
                }}
                disabled={selectedAsset.balance === 0}
                className="border border-[var(--color-border)] dark:border-[var(--color-border-dark)] uv-text-primary py-3 rounded-xl font-bold flex items-center justify-center gap-2 disabled:opacity-50"
              >
                <Icons.Send size={18} /> {t('send')}
              </button>
              <button
                onClick={() => setActiveSheet('receive')}
                className="border border-[var(--color-border)] dark:border-[var(--color-border-dark)] uv-text-primary py-3 rounded-xl font-bold flex items-center justify-center gap-2"
              >
                <Icons.Receive size={18} /> {t('receive')}
              </button>
            </div>

            {/* Solo los activos que el servidor cotiza admiten alertas. */}
            {SIMBOLOS_DEL_CATALOGO.includes(selectedAsset.symbol) && (
              <button
                onClick={() => abrirAlertas(selectedAsset.symbol)}
                className="w-full border border-[var(--color-border)] dark:border-[var(--color-border-dark)] uv-text-primary py-3 rounded-xl font-bold flex items-center justify-center gap-2"
              >
                <Icons.Bell size={18} aria-hidden="true" /> {t('crypto_alert_from_asset')}
              </button>
            )}

            {/* Solo los activos del programa de staking del servidor. USDT y
                USDC salieron del programa; SOL estaba y no tenia el boton. */}
            {comprasAbiertas === true && selectedAsset.balance > 0 && tieneStaking(selectedAsset.symbol) && (
              <button
                onClick={() => { setTradeError(''); setActiveSheet('stake'); }}
                className="w-full bg-purple-600 text-white py-3 rounded-xl font-bold flex items-center justify-center gap-2"
              >
                <Icons.Percent size={18} /> {t('crypto_do_staking')}
              </button>
            )}
          </div>
        </BottomSheet>
      )}

      {/* Buy Sheet */}
      <BottomSheet isOpen={activeSheet === 'buy'} onClose={() => { setActiveSheet('none'); setAmount(''); setTradeError(''); }} title={`${t('buy')} ${selectedAsset?.symbol || t('crypto_generic')}`}>
        <div className="space-y-6">
          <div className="uv-surface-2 rounded-xl p-4">
            <label className="text-xs text-gray-500 font-bold">{t('select_crypto')}</label>
            <select
              className="w-full bg-transparent text-lg font-bold uv-text-primary mt-2 outline-none"
              value={selectedAsset?.symbol || ''}
              onChange={(e) => setSelectedAsset(state.crypto.assets.find(a => a.symbol === e.target.value) || null)}
            >
              {state.crypto.assets.map(a => (
                <option key={a.symbol} value={a.symbol}>{a.name} ({a.symbol}) - {montoUsd(a.currentPrice, a.currentPrice)}</option>
              ))}
            </select>
            {/* Lo que vale una unidad, en las dos monedas: el selector solo
                la da en dolares. */}
            {selectedAsset && selectedAsset.currentPrice > 0 && (
              <p className="text-sm uv-text-secondary mt-1 tabular-nums">
                1 {selectedAsset.symbol} = {formatUsd(selectedAsset.currentPrice)}
                {crcDesdeUsd(selectedAsset.currentPrice) !== null && <> ≈ {crcDesdeUsd(selectedAsset.currentPrice)}</>}
              </p>
            )}
            {precioDeMercado(selectedAsset) && <AtribucionCoinGecko />}
          </div>

          <div className="text-center">
            <label className="text-sm text-gray-500">{t('invest_amount')} (USD)</label>
            <div className="flex items-center justify-center gap-2 mt-2">
              <span className="text-4xl font-bold uv-text-primary">$</span>
              <CampoMonto
                value={amount}
                onChange={setAmount}
                placeholder="0.00"
                autoWidth
                className="text-5xl font-bold bg-transparent max-w-full text-center outline-none uv-text-primary"
              />
            </div>
            {/* Sin precio la division da Infinity y formatCrypto lo imprime
                como "0": un estimado de cero cripta por el monto tecleado. */}
            {amount && selectedAsset && selectedAsset.currentPrice > 0 && (
              <p className="text-sm text-gray-500 mt-2">
                ≈ {formatCrypto(parseFloat(amount) / selectedAsset.currentPrice)} {selectedAsset.symbol}
              </p>
            )}
          </div>

          <div className="flex gap-2">
            {[50, 100, 250, 500].map(preset => (
              <button
                key={preset}
                onClick={() => setAmount(preset.toString())}
                className="flex-1 py-2 bg-[var(--color-surface-muted)] dark:bg-[var(--color-surface-muted-dark)] rounded-lg text-sm font-bold text-slate-700 dark:text-gray-300"
              >
                ${preset}
              </button>
            ))}
          </div>

          <ErrorALaVista mensaje={tradeError} className="text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-sm mb-3 text-center" />
          {sinPrecio(selectedAsset) && (
            <p className="text-sm text-center uv-text-muted">{t('crypto_action_needs_price')}</p>
          )}
          <button
            onClick={handleBuy}
            disabled={isTrading || !amount || parseFloat(amount) <= 0 || sinPrecio(selectedAsset)}
            className="w-full bg-green-500 text-white py-4 rounded-xl font-bold disabled:opacity-50"
          >
            {isTrading ? t('processing') : <>{t('buy')} {selectedAsset?.symbol}</>}
          </button>

          {/* Alternative: fund with card/bank via an external on-ramp (scaffold).
              "Buy" above spends the in-app fiat balance; this routes to a provider. */}
          <button
            onClick={() => setActiveSheet('onramp')}
            className="w-full border-2 border-[var(--color-primary)] text-[var(--color-primary)] dark:text-[var(--color-primary-light)] py-3.5 rounded-xl font-bold flex items-center justify-center gap-2"
          >
            <Icons.Card size={18} /> {t('crypto_onramp_cta')}
          </button>
        </div>
      </BottomSheet>

      {/* On-ramp (buy crypto with card/bank) — honest scaffold; moves no funds */}
      <BottomSheet isOpen={activeSheet === 'onramp'} onClose={() => setActiveSheet('none')} title={t('crypto_onramp_cta')}>
        <div className="flex flex-col items-center text-center py-8 px-4 gap-4">
          <div className="w-16 h-16 rounded-2xl uv-surface-2 flex items-center justify-center">
            <Icons.Card size={30} className="text-[var(--color-primary)] dark:text-[var(--color-primary-light)]" />
          </div>
          <h3 className="text-lg font-bold uv-text-primary">{t('crypto_onramp_soon_title')}</h3>
          <p className="text-sm text-gray-500 max-w-[320px]">{t('crypto_onramp_soon_desc')}</p>
        </div>
        {/* ON-RAMP INTEGRATION POINT (when a provider account + destination wallet exist):
            replace the body above with a hosted widget iframe, e.g. Onramper:
              const url = `https://buy.onramper.com/?apiKey=${import.meta.env.VITE_ONRAMPER_API_KEY}`
                + `&defaultCrypto=${selectedAsset?.symbol}&defaultFiat=USD`
                + `&wallets=${selectedAsset?.symbol}:${destinationWalletAddress}`;
              <iframe src={url} allow="accelerometer; camera; microphone; payment"
                className="w-full h-[620px] rounded-xl border-0" title="On-ramp" />
            Transak/MoonPay are alternates (MoonPay's URL must be signed server-side).
            Doubly gated: needs a provider account AND live crypto custody/deposit
            address (on-chain deposits are not live yet — see crypto_deposit_unavailable_desc). */}
      </BottomSheet>

      {/* Sell Sheet */}
      <BottomSheet isOpen={activeSheet === 'sell'} onClose={() => { setActiveSheet('none'); setAmount(''); setTradeError(''); }} title={`${t('sell')} ${selectedAsset?.symbol || ''}`}>
        <div className="space-y-6">
          {selectedAsset && (
            <div className="uv-surface-2 rounded-xl p-4">
              <div className="flex justify-between items-center">
                <span className="uv-text-muted">{t('available')}</span>
                <span className="font-bold uv-text-primary">{formatCrypto(selectedAsset.balance)} {selectedAsset.symbol}</span>
              </div>
            </div>
          )}

          <div className="text-center">
            <label className="text-sm text-gray-500">{t('crypto_amount_to_sell')}</label>
            {/* min-w-0 en el campo: sin eso no se achica dentro de la fila, y con un
                monto largo la fila entera se salia de la hoja por los dos lados y
                cortaba el primer digito y el simbolo. */}
            <div className="flex items-center justify-center gap-2 mt-2">
              <CampoMonto
                decimals={6}
                thousands={false}
                value={amount}
                onChange={setAmount}
                placeholder="0.00"
                autoWidth
                className="text-5xl font-bold bg-transparent max-w-full min-w-0 text-center outline-none uv-text-primary"
              />
              <span className="text-2xl font-bold text-gray-400">{selectedAsset?.symbol}</span>
            </div>
            {/* El estimado va en la moneda en que se recibe: con colones
                marcado (la opcion por defecto) se mostraba en dolares. */}
            {amount && selectedAsset && !(convertTo === 'CRC' && crcRate === null) && (
              <>
                <p className="text-sm text-gray-500 mt-2 tabular-nums">
                  ≈ {selectedAsset.currentPrice > 0 && convertTo === 'CRC'
                    ? crcDesdeUsd(parseFloat(amount) * selectedAsset.currentPrice)
                    : montoUsd(parseFloat(amount) * selectedAsset.currentPrice, selectedAsset.currentPrice)}
                </p>
                {precioDeMercado(selectedAsset) && <AtribucionCoinGecko />}
              </>
            )}
          </div>

          <div className="uv-surface-2 rounded-xl p-4">
            <label className="text-xs text-gray-500 font-bold">{t('receive_in')}</label>
            <div className="flex gap-2 mt-2">
              {['CRC', 'USD'].map(ccy => (
                <button
                  key={ccy}
                  onClick={() => setConvertTo(ccy)}
                  className={`flex-1 py-2 rounded-lg font-bold ${convertTo === ccy ? 'bg-[var(--color-primary-fill)] hover:bg-[var(--color-primary-hover)] text-white' : 'bg-gray-200 dark:bg-gray-700 text-gray-600 dark:text-gray-300'}`}
                >
                  {ccy}
                </button>
              ))}
            </div>
          </div>

          <ErrorALaVista mensaje={tradeError} className="text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-sm mb-3 text-center" />
          {sinPrecio(selectedAsset) && (
            <p className="text-sm text-center uv-text-muted">{t('crypto_action_needs_price')}</p>
          )}
          {convertTo === 'CRC' && crcRate === null && (
            <p className="text-sm text-center uv-text-muted">{t('crypto_sell_crc_needs_rate')}</p>
          )}
          <button
            onClick={handleSell}
            disabled={isTrading || !amount || parseFloat(amount) <= 0 || parseFloat(amount) > (selectedAsset?.balance || 0) || sinPrecio(selectedAsset) || (convertTo === 'CRC' && crcRate === null)}
            className="w-full bg-red-500 text-white py-4 rounded-xl font-bold disabled:opacity-50"
          >
            {isTrading ? t('processing') : <>{t('crypto_sell_and_receive')} {convertTo}</>}
          </button>
        </div>
      </BottomSheet>

      {/* Convert Sheet */}
      <BottomSheet isOpen={activeSheet === 'convert'} onClose={() => { setActiveSheet('none'); setAmount(''); setTradeError(''); }} title={`${t('convert')} ${t('crypto_generic')}`}>
        <div className="space-y-6">
          {/* Sin activos no hay nada que convertir: decirlo es mejor que una
              hoja con selectores vacios que ignora los clics en silencio. */}
          {assetsWithBalance.length === 0 && (
            <p className="text-sm uv-text-secondary bg-[var(--color-warning-soft,rgba(245,158,11,0.12))] text-[var(--color-warning,#F59E0B)] rounded-xl px-4 py-3">
              {t('crypto_no_assets_to_convert')}
            </p>
          )}
          <div className="uv-surface-2 rounded-xl p-4">
            <label className="text-xs text-gray-500 font-bold">{t('from')}</label>
            <select
              className="w-full bg-transparent text-lg font-bold uv-text-primary mt-2 outline-none"
              value={selectedAsset?.symbol || ''}
              onChange={(e) => {
                const from = state.crypto.assets.find(a => a.symbol === e.target.value) || null;
                setSelectedAsset(from);
                // Nadie convierte un activo en si mismo: si el destino paso a
                // ser el mismo, correrlo al primero que quede.
                if (from && from.symbol === convertToAsset) {
                  setConvertToAsset(state.crypto.assets.find(a => a.symbol !== from.symbol)?.symbol || '');
                }
              }}
            >
              {assetsWithBalance.map(a => (
                <option key={a.symbol} value={a.symbol}>{a.name} - {formatCrypto(a.balance)} {t('crypto_available_suffix')}</option>
              ))}
            </select>
          </div>

          <div className="text-center">
            <CampoMonto
              decimals={6}
              thousands={false}
              value={amount}
              onChange={setAmount}
              placeholder="0.00"
              autoWidth
              className="text-4xl font-bold bg-transparent max-w-full text-center outline-none uv-text-primary"
            />
          </div>

          <div className="flex justify-center">
            <div className="w-10 h-10 bg-gray-200 dark:bg-gray-700 rounded-full flex items-center justify-center">
              <Icons.ArrowDownUp size={20} className="uv-text-muted" />
            </div>
          </div>

          <div className="uv-surface-2 rounded-xl p-4">
            <label className="text-xs text-gray-500 font-bold">{t('crypto_to_label')}</label>
            <select
              className="w-full bg-transparent text-lg font-bold uv-text-primary mt-2 outline-none"
              value={convertToAsset}
              onChange={(e) => setConvertToAsset(e.target.value)}
            >
              {state.crypto.assets.filter(a => a.symbol !== selectedAsset?.symbol).map(a => (
                <option key={a.symbol} value={a.symbol}>{a.name} ({a.symbol})</option>
              ))}
            </select>
          </div>

          {/* El `|| 1` que habia aqui tapaba la falta del precio de destino
              tratando la cripto como si valiera un dolar. */}
          {amount && selectedAsset && convertToAsset && !sinPrecioConversion && destinoConversion && (
            <div className="text-center text-gray-500">
              {t('crypto_receive_approx')}: <span className="font-bold uv-text-primary">
                {formatCrypto((parseFloat(amount) * selectedAsset.currentPrice) / destinoConversion.currentPrice)} {convertToAsset}
              </span>
              {(precioDeMercado(selectedAsset) || precioDeMercado(destinoConversion)) && <AtribucionCoinGecko />}
            </div>
          )}

          <ErrorALaVista mensaje={tradeError} className="text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-sm text-center" />

          {sinPrecioConversion && assetsWithBalance.length > 0 && (
            <p className="text-sm text-center uv-text-muted">{t('crypto_action_needs_price')}</p>
          )}

          <button
            onClick={handleConvert}
            disabled={isTrading || !convertToAsset || !amount || parseFloat(amount) <= 0 || parseFloat(amount) > (selectedAsset?.balance || 0) || sinPrecioConversion}
            className="w-full bg-blue-500 text-white py-4 rounded-xl font-bold disabled:opacity-50"
          >
            {isTrading ? t('processing') : t('convert')}
          </button>
        </div>
      </BottomSheet>

      {/* Hoja de envio: a otra persona de KiramoPay, escaneando SU codigo.
          Antes pedia una direccion de cadena escrita a mano; no habia ninguna
          cadena a la cual mandarla, y lo que se tecleara ahi no cambiaba nada
          de lo que la pantalla hacia despues. */}
      <BottomSheet isOpen={activeSheet === 'send'} onClose={cerrarEnvio} title={`${t('send')} ${selectedAsset?.symbol || ''}`}>
        {!sendQr ? (
          <QrScannerPanel
            active={activeSheet === 'send'}
            onDecode={aceptarQrDeEnvio}
            hint={t('crypto_send_scan_hint')}
            error={sendPreviewError ? mensajeDeErrorCripto({ code: sendPreviewError }, t) : ''}
          />
        ) : (
          <div className="space-y-6">
            {/* A quien le llega va PRIMERO. El nombre lo resuelve el servidor
                desde el codigo; mientras no conteste no hay a quien nombrar, y
                la pantalla lo dice en vez de inventarlo. */}
            <div className="uv-surface-2 rounded-xl p-4 flex items-center justify-between gap-3">
              <div className="min-w-0">
                <p className="text-xs uv-text-muted">{t('crypto_send_recipient')}</p>
                <p className="text-lg font-bold uv-text-primary truncate">
                  {sendPreview
                    ? sendPreview.recipientName
                    : (sendPreviewLoading ? t('qr_verificando') : SIN_DATO)}
                </p>
              </div>
              <button
                onClick={() => { setSendQr(''); setSendPreviewRes(null); setSendQrError(''); }}
                className="text-sm font-bold text-[var(--color-primary)] dark:text-[var(--color-primary-light)] flex-shrink-0 uv-focus-ring rounded-lg px-2 py-1"
              >
                {t('crypto_send_rescan')}
              </button>
            </div>

            <div className="text-center">
              <label className="text-sm text-gray-500">{t('amount')}</label>
              <div className="flex items-center justify-center gap-2 mt-2">
                <CampoMonto
                  decimals={8}
                  thousands={false}
                  value={amount}
                  onChange={setAmount}
                  placeholder="0.00"
                  autoWidth
                  className="text-4xl font-bold bg-transparent max-w-full min-w-0 text-center outline-none uv-text-primary"
                />
                <span className="text-xl font-bold text-gray-400">{selectedAsset?.symbol}</span>
              </div>
              <p className="text-sm text-gray-500 mt-2">{t('available')}: {formatCrypto(selectedAsset?.balance || 0)} {selectedAsset?.symbol}</p>
            </div>

            {/* Los tres numeros son los que devolvio el servidor, el mismo que
                despues cobra. La comision de KiramoPay se cobra en este mismo
                activo y la paga quien envia: por eso el saldo baja mas de lo
                que le llega a la otra persona, y las dos cifras se muestran
                juntas en vez de una sola. */}
            {sendPreview && (
              <div className="uv-surface-2 rounded-2xl divide-y divide-[var(--color-border)] dark:divide-[var(--color-border-dark)]">
                {[
                  { label: t('crypto_send_you_send'), value: `${formatCrypto(sendPreview.amount, 8)} ${sendPreview.asset}` },
                  { label: t('crypto_send_balance_drops'), value: `${formatCrypto(sendPreview.total, 8)} ${sendPreview.asset}` },
                  { label: `${t('crypto_send_recipient')} ${sendPreview.recipientName}`, value: `${formatCrypto(sendPreview.amount, 8)} ${sendPreview.asset}` },
                  { label: t('crypto_send_fee_label'), value: `${sendPreview.feePercent.toFixed(2)}%` },
                ].map(fila => (
                  <div key={fila.label} className="flex items-center justify-between gap-4 px-4 py-3">
                    <span className="text-sm uv-text-muted min-w-0 truncate">{fila.label}</span>
                    <span className="text-sm font-semibold uv-text-primary tabular-nums flex-shrink-0">{fila.value}</span>
                  </div>
                ))}
              </div>
            )}

            {/* La vista previa no mira el saldo: con la comision adentro, el
                monto que cabe justo deja de caber. Se dice aqui y no al
                confirmar. */}
            {sendPreview && sendPreview.total > (selectedAsset?.balance ?? 0) && (
              <p className="text-sm text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-center">{t('crypto_err_insufficient_asset')}</p>
            )}

            {sendPreviewError && (
              <p className="text-sm text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-center" aria-live="polite">
                {mensajeDeErrorCripto({ code: sendPreviewError }, t)}
              </p>
            )}

            <ErrorALaVista mensaje={tradeError} className="text-sm text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-center" />

            <button
              onClick={() => setShowSendConfirm(true)}
              disabled={
                !sendPreview ||
                sendPreviewLoading ||
                isTrading ||
                sendPreview.total > (selectedAsset?.balance ?? 0)
              }
              className="w-full bg-orange-500 text-white py-4 rounded-xl font-bold disabled:opacity-50"
            >
              {sendPreviewLoading ? t('processing') : <>{t('send')} {selectedAsset?.symbol}</>}
            </button>
          </div>
        )}
      </BottomSheet>

      {/* Confirmacion antes de enviar: un envio no se deshace. Los numeros son
          los de la vista previa del servidor, no los del telefono. */}
      <ConfirmSendSheet
        isOpen={showSendConfirm}
        onClose={() => setShowSendConfirm(false)}
        onConfirm={handleSend}
        processing={isTrading}
        quantity={{ value: formatCrypto(sendPreview?.amount ?? 0, 8), unit: sendPreview?.asset || '' }}
        recipient={sendPreview?.recipientName || ''}
        recipientDetail={t('crypto_send_kiramopay')}
        confirmLabel={rellenar(t('envio_enviar_monto'), { monto: `${formatCrypto(sendPreview?.amount ?? 0, 8)} ${sendPreview?.asset || ''}` })}
        warning={t('crypto_send_irreversible')}
        rows={[
          {
            label: t('envio_recibe_sin_nombre'),
            value: `${formatCrypto(sendPreview?.amount ?? 0, 8)} ${sendPreview?.asset || ''}`,
          },
          {
            label: t('crypto_send_balance_drops'),
            value: `${formatCrypto(sendPreview?.total ?? 0, 8)} ${sendPreview?.asset || ''}`,
          },
          {
            label: t('crypto_send_fee_label'),
            value: `${formatCrypto(sendPreview?.fee ?? 0, 8)} ${sendPreview?.asset || ''} (${(sendPreview?.feePercent ?? 0).toFixed(2)}%)`,
            note: t('crypto_send_fee_note'),
          },
        ]}
      />

      {/* Receive Sheet */}
      <BottomSheet isOpen={activeSheet === 'receive'} onClose={() => setActiveSheet('none')} title={`${t('receive')} ${selectedAsset?.symbol || ''}`}>
        <div className="flex flex-col items-center text-center py-8 px-4 gap-4">
          <div className="w-16 h-16 rounded-2xl uv-surface-2 flex items-center justify-center">
            <Icons.Clock size={30} className="text-[var(--color-primary)] dark:text-[var(--color-primary-light)]" />
          </div>
          <h3 className="text-lg font-bold uv-text-primary">{t('crypto_deposit_unavailable_title')}</h3>
          <p className="text-sm text-gray-500 max-w-[300px]">{t('crypto_deposit_unavailable_desc')}</p>
        </div>
      </BottomSheet>

      {/* Stake Sheet */}
      <BottomSheet isOpen={activeSheet === 'stake'} onClose={() => { setActiveSheet('none'); setAmount(''); setTradeError(''); }} title={`${t('staking')} ${selectedAsset?.symbol || ''}`}>
        <div className="space-y-6">
          <div className="bg-gradient-to-r from-purple-100 to-indigo-100 dark:from-purple-900/30 dark:to-indigo-900/30 rounded-xl p-4">
            <p className="text-sm text-gray-600 dark:text-gray-300">{t('crypto_staking_sin_rendimiento')}</p>
          </div>

          <div className="text-center">
            <label className="text-sm text-gray-500">{t('crypto_amount_to_stake')}</label>
            <div className="flex items-center justify-center gap-2 mt-2">
              <CampoMonto
                decimals={6}
                thousands={false}
                value={amount}
                onChange={setAmount}
                placeholder="0.00"
                autoWidth
                className="text-4xl font-bold bg-transparent max-w-full min-w-0 text-center outline-none uv-text-primary"
              />
              <span className="text-xl font-bold text-gray-400">{selectedAsset?.symbol}</span>
            </div>
            <p className="text-sm text-gray-500 mt-2">{t('available')}: {formatCrypto(selectedAsset?.balance || 0)} {selectedAsset?.symbol}</p>
          </div>

          <ErrorALaVista mensaje={tradeError} className="text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-sm text-center" />

          <button
            onClick={handleStake}
            disabled={isTrading || !amount || parseFloat(amount) <= 0 || parseFloat(amount) > (selectedAsset?.balance || 0) || !tieneStaking(selectedAsset?.symbol)}
            className="w-full bg-purple-600 text-white py-4 rounded-xl font-bold disabled:opacity-50"
          >
            {isTrading ? t('processing') : t('start_staking')}
          </button>
        </div>
      </BottomSheet>

      {/* Transaction Detail Sheet */}
      {selectedTx && (() => {
        const lectura = leerMovimiento(selectedTx);
        const monedaPrecio = selectedTx.priceCurrency ?? 'USD';
        const fila = 'flex justify-between gap-3 py-3 border-b border-[var(--color-border)] dark:border-[var(--color-border-dark)]';
        // Cada estado con su nombre y su color: todo lo que no era completado
        // ni pendiente se decia "Fallida", tambien lo que la app no conoce.
        const estado = estiloDeEstadoCripto(selectedTx);
        const IconoEstado = estado.icon;
        // Lo fallido no movio nada: sus montos van tachados, no en verde.
        const tachado = criptoNoSeMovio(selectedTx);
        const montoEntregado = tachado ? 'uv-text-muted line-through' : 'uv-text-primary';
        const montoRecibido = tachado ? 'uv-text-muted line-through' : 'text-green-500';
        return (
          <BottomSheet isOpen={activeSheet === 'txDetail'} onClose={() => setActiveSheet('none')} title={t('transaction_details')}>
            <div className="space-y-4">
              <div className="flex flex-col items-center py-4">
                <div className="w-16 h-16 rounded-full bg-[var(--color-surface-muted)] dark:bg-[var(--color-surface-muted-dark)] flex items-center justify-center mb-3">
                  {getTxIcon(selectedTx.type)}
                </div>
                <h3 className="text-xl font-bold uv-text-primary">{getTxLabel(selectedTx.type)}</h3>
                <p className="uv-text-muted">{fechaLegible(selectedTx.date, language, '')}</p>
              </div>

              <div className="space-y-3">
                <div className={fila}>
                  <span className="uv-text-muted">{t('crypto_asset_label')}</span>
                  <span className="font-bold uv-text-primary text-right">{selectedTx.fromAsset}{selectedTx.toAsset ? ` → ${selectedTx.toAsset}` : ''}</span>
                </div>
                {/* En un intercambio, las dos patas por separado: lo que se
                    entrego y lo que se recibio, cada una en su moneda. */}
                {lectura.entrega && lectura.recibe ? (
                  <>
                    <div className={fila}>
                      <span className="uv-text-muted">{t('crypto_tx_gave')}</span>
                      <span className={`font-bold ${montoEntregado} tabular-nums text-right`}>{formatMonto(lectura.entrega.monto, lectura.entrega.activo)}</span>
                    </div>
                    <div className={fila}>
                      <span className="uv-text-muted">{t('crypto_tx_got')}</span>
                      <span className={`font-bold ${montoRecibido} tabular-nums text-right`}>{formatMonto(lectura.recibe.monto, lectura.recibe.activo)}</span>
                    </div>
                  </>
                ) : (
                  <div className={fila}>
                    <span className="uv-text-muted">{t('amount')}</span>
                    <span className={`font-bold ${montoEntregado} tabular-nums text-right`}>{formatCrypto(lectura.principal.monto)} {lectura.principal.activo}</span>
                  </div>
                )}
                {selectedTx.price > 0 && (
                  <div className={fila}>
                    <span className="uv-text-muted">{t('crypto_price')}</span>
                    <span className="font-bold uv-text-primary tabular-nums text-right">
                      {formatMonto(selectedTx.price, monedaPrecio)}
                      {selectedTx.type === 'convert' && selectedTx.toAsset ? ` / ${selectedTx.toAsset}` : ''}
                    </span>
                  </div>
                )}
                <div className={fila}>
                  <span className="uv-text-muted">{t('crypto_fee')}</span>
                  <span className="font-bold uv-text-primary tabular-nums text-right">{formatMonto(selectedTx.fee, monedaPrecio)}</span>
                </div>
                {/* El total en dolares solo tiene sentido donde el precio va en
                    dolares y no hay ya una pata en fiat que lo diga. */}
                {!lectura.entrega && monedaPrecio === 'USD' && selectedTx.price > 0 && (
                  <div className={fila}>
                    <span className="uv-text-muted">{t('crypto_total_usd')}</span>
                    <span className={`font-bold ${montoEntregado} tabular-nums text-right`}>{formatUsd(lectura.principal.monto * selectedTx.price)}</span>
                  </div>
                )}
                {/* La otra persona del envio. Aqui iba un "Hash TX": un hash
                    de cadena inventado con Math.random() para una cripto que
                    no esta en ninguna cadena. Lo que si existe del otro lado
                    de un envio es alguien de KiramoPay. */}
                {selectedTx.counterpartyName && (
                  <div className={fila}>
                    <span className="uv-text-muted">
                      {selectedTx.type === 'send' ? t('crypto_tx_sent_to') : t('crypto_tx_received_from')}
                    </span>
                    <span className="font-bold uv-text-primary text-right truncate">{selectedTx.counterpartyName}</span>
                  </div>
                )}
                <div className="flex justify-between items-center py-3">
                  <span className="uv-text-muted">{t('status')}</span>
                  <span className={`inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-xs font-bold ${estado.chip}`}>
                    <IconoEstado size={12} aria-hidden="true" />
                    {t(estado.clave)}
                  </span>
                </div>
              </div>
              {/* `principal` es la cripto del movimiento; el precio es el suyo. */}
              {selectedTx.price > 0 && !SIMBOLOS_SIN_FEED.includes(lectura.principal.activo) && (
                <AtribucionCoinGecko className="text-center" />
              )}
            </div>
          </BottomSheet>
        );
      })()}

      <HojaAlertasDePrecio
        isOpen={activeSheet === 'alerts'}
        onClose={() => setActiveSheet('none')}
        alertas={alertas}
        activos={state.crypto.assets}
        activoInicial={alertaActivo}
      />

      {/* Desafio de MFA para operaciones de monto alto. El backend las rechaza
          con MFA_REQUIRED; al verificar el codigo se reintenta la misma. */}
      <MfaChallengeSheet
        isOpen={showMfa}
        onClose={() => {
          setShowMfa(false);
          setPendingTrade(null);
        }}
        onVerified={() => {
          setShowMfa(false);
          const operacion = pendingTrade;
          setPendingTrade(null);
          if (operacion === 'buy') handleBuy();
          else if (operacion === 'sell') handleSell();
          // El envio se reintenta con LA MISMA llave: el primer intento se
          // rechazo antes de mover nada, y si llegara a haberse cobrado, el
          // servidor devuelve ese envio en vez de hacer otro.
          else if (operacion === 'send') handleSend();
        }}
      />

      {/* La operacion repetida. Va fija sobre la barra de navegacion y no en el
          encabezado: a comprar, enviar o apartar se llega tambien desde el
          detalle de un activo, con la pagina ya desplazada, y ahi el
          encabezado no se ve. Las hojas se abren por encima.

          La region viva existe siempre, vacia o no, como en OfflineBanner: un
          lector de pantalla solo anuncia cambios en una region que ya estaba
          en el documento. */}
      <div
        role="status"
        aria-live="polite"
        className="pointer-events-none fixed inset-x-0 z-[45]"
        style={{ bottom: `calc(${SOBRE_LA_BARRA})` }}
      >
        {yaHecha && (
          // El ancho es el de la columna de contenido, con su mismo margen.
          <div className="max-w-2xl mx-auto px-4 animate-fade-in-scale">
            <div
              ref={avisoRef}
              className="pointer-events-auto flex items-start gap-2.5 rounded-2xl bg-[var(--color-navy-900)] text-white p-3 pr-1.5 uv-shadow-floating ring-1 ring-white/10"
            >
              <Icons.CheckCircle size={18} aria-hidden="true" className="shrink-0 mt-0.5 text-[var(--color-success)]" />
              <div className="min-w-0 flex-1">
                <p className="text-sm font-bold">{t('crypto_already_done')}</p>
                <p className="text-xs text-white/80 mt-0.5">
                  {t(
                    yaHecha === 'al-dia'
                      ? 'crypto_already_done_hint'
                      : yaHecha === 'sin-actualizar'
                        ? 'crypto_already_done_stale'
                        : 'crypto_already_done_updating',
                  )}
                </p>
                {yaHecha === 'sin-actualizar' && (
                  <button
                    type="button"
                    onClick={() => {
                      traerTrasRepeticion();
                      cerrarAvisoRef.current?.focus();
                    }}
                    className="mt-1.5 -ml-2 h-9 px-2 inline-flex items-center gap-1.5 rounded-lg text-xs font-bold text-white hover:bg-white/10 transition-colors"
                  >
                    <Icons.RefreshCw size={14} aria-hidden="true" />
                    {t('error_retry')}
                  </button>
                )}
              </div>
              <button
                ref={cerrarAvisoRef}
                type="button"
                onClick={() => setYaHecha(null)}
                aria-label={t('close')}
                className="shrink-0 -my-1.5 w-11 h-11 flex items-center justify-center rounded-full text-white/80 hover:text-white hover:bg-white/10 transition-colors"
              >
                <Icons.X size={16} aria-hidden="true" />
              </button>
            </div>
          </div>
        )}
      </div>
    </div>
  );
};
