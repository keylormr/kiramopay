import React, { useEffect, useRef, useState } from 'react';
import { useLanguage } from '@/i18n/LanguageContext';
import { useApp } from '@/hooks/useApp';
import { Icons } from '@/components/Icons';
import { Button } from '@/components/ui';
import { BottomSheet } from '@/components/BottomSheet';
import { BotonCompartirQr } from '@/components/BotonCompartirQr';
import { CampoMonto } from '@/components/CampoMonto';
import { QRCodeSVG } from 'qrcode.react';
import { getApiLayer } from '@/api';
import { llaveDelIntento, soltarIntento } from '@/services/intentoPendiente';
import { mensajeDeRechazo } from '@/i18n/mensajesDeError';
import type {
  QRMerchant,
  QRPayment,
  QRPaymentCode,
  QRCharge,
  CatalogItem,
  MerchantLocation,
  ResumenDelComercio,
  MediosDeCobro,
} from '@/api/repositories/qrpayment.repository';
import { mensajeDelRechazoDelCobro, minutosParaVencer, textoDeDuracion } from '@/utils/erroresQr';
import { conteoConPlural } from '@/utils/conteo';
import { formatMoney, type CurrencyCode } from '@/utils/money';
import { movimientoDeCobro, type MovimientoDelComercio } from '@/utils/movimientosDelComercio';
import { DetalleDeMovimiento } from './DetalleDeMovimiento';
import { MovimientoFila } from './MovimientoFila';
import { VentasDelNegocio, ventasDelPeriodo } from './VentasDelNegocio';
import { PanelLightning, SelectorDeMedio, type MedioDeCobro } from './CobroLightning';
import { sinpeMovilLegible } from '@/utils/lightning';
import { rellenar } from '@/utils/planes';

interface Props {
  merchant: QRMerchant;
  payments: QRPayment[];
  /** La lista no se pudo traer: sin esto, "vendido hoy" mostraria 0 como hecho. */
  paymentsFailed?: boolean;
  onReload: () => void;
}

const CLAVES_DEL_RECHAZO_DEL_RETIRO: Readonly<Record<string, string>> = {
  // Sin respuesta, el retiro pudo haber salido. La llave se conserva, y eso es
  // lo que permite decir que reintentar no lo hace dos veces.
  NETWORK_ERROR: 'business_withdraw_sin_confirmar',
  // El 500 es lo mismo: el servidor fallo y el retiro pudo haber salido.
  WITHDRAW_FAILED: 'business_withdraw_sin_confirmar',
  LLAVE_REUTILIZADA: 'err_llave_reutilizada',
  MERCHANT_INSUFFICIENT_BALANCE: 'business_err_saldo_insuficiente',
};

export const BusinessHomeView: React.FC<Props> = ({ merchant, payments, paymentsFailed = false, onReload }) => {
  const { t } = useLanguage();
  const { state } = useApp();
  const base = state.accounts.find((a) => a.ccy === state.baseCurrency) || state.accounts[0];
  const ccy = base?.ccy ?? 'CRC';
  const symbol = base?.symbol ?? '₡';

  // What the screen shows depends on the caller's role: a cashier collects
  // and sees the sales, but the till (balance + withdraw) is not theirs.
  const isOwner = merchant.role === 'owner';
  const canSeeBalance = isOwner || merchant.role === 'manager';

  const [showCharge, setShowCharge] = useState(false);
  const [amount, setAmount] = useState('');
  const [generating, setGenerating] = useState(false);
  // El rotulo del mostrador: una sola fila por (comercio, sucursal, moneda),
  // que no cambia jamas. Antes cada toque de "Generar QR" creaba una identidad
  // nueva, permanente y pagable para siempre.
  const [code, setCode] = useState<QRPaymentCode | null>(null);
  // La sede a la que pertenece el codigo que se ve: cambiar la sede en la lista
  // no cambia el QR hasta que llega el nuevo, y la imagen debe decir la del QR.
  const [sedeDelRotulo, setSedeDelRotulo] = useState('');
  // El <svg> del QR en pantalla: de ahi sale la imagen que se comparte.
  const qrRef = useRef<HTMLDivElement>(null);
  // El cobro de la venta en curso, con su propio QR.
  const [cobro, setCobro] = useState<QRCharge | null>(null);
  const [error, setError] = useState('');

  // Charge composition: catalog items and the location the charge is for.
  const [catalog, setCatalog] = useState<CatalogItem[]>([]);
  const [locations, setLocations] = useState<MerchantLocation[]>([]);
  const [cart, setCart] = useState<Record<string, number>>({});
  const [locationId, setLocationId] = useState('');
  // Como cobra el comercio fuera de KiramoPay (Lightning y SINPE Movil). null =
  // no se pudo leer: no se ofrece nada que el servidor no confirmo.
  const [medios, setMedios] = useState<MediosDeCobro | null>(null);
  const [medio, setMedio] = useState<MedioDeCobro>('kiramopay');

  // Business balance: the shop's own money, separate from the owner's wallet.
  const [balance, setBalance] = useState<number | null>(null);
  const [showWithdraw, setShowWithdraw] = useState(false);
  const [wdAmount, setWdAmount] = useState('');
  const [withdrawing, setWithdrawing] = useState(false);
  const [wdError, setWdError] = useState('');
  // La llave del retiro, atada a lo que se retira: el comercio, el monto y la
  // moneda. Se armaba con la hora de cada toque, asi que cada reintento
  // llevaba una nueva, y si la red se cortaba despues de que el retiro salio,
  // volver a tocar "Retirar" lo hacia otra vez. Ahora se conserva —tambien al
  // cerrar la hoja— hasta que el retiro sale, el servidor contesta que ya
  // estaba hecho o dice que la llave es de otro retiro. Otro monto es otro
  // retiro, y lleva otra llave sola.
  //
  // Vive fuera de la pantalla (ver intentoPendiente): ir a Reportes, bloquear
  // la app o recargarla desmonta este inicio, y volver a retirar lo mismo tiene
  // que llevar la misma llave igual. Una por retiro pendiente (monto y
  // moneda), hasta diez por comercio.
  const persona = state.user?.id ?? '';
  const ambitoDelRetiro = `retiro|${merchant.id}`;
  const llaveDelRetiro = (firma: string) =>
    llaveDelIntento(persona, ambitoDelRetiro, firma, () => `mwd:${
      typeof crypto !== 'undefined' && 'randomUUID' in crypto
        ? crypto.randomUUID()
        : `${Date.now()}-${Math.random().toString(36).slice(2)}`
    }`);
  // El retiro que ya estaba hecho (la repeticion): se dice en el inicio.
  const [retiroYaHecho, setRetiroYaHecho] = useState(false);

  // Las ventas de hoy, de 7 dias y del mes las cuenta el servidor, en el dia de
  // calendario de quien mira. undefined = cargando; null = no se pudo traer: no
  // se pinta un cero en su lugar. Se vuelve a pedir cada vez que la lista de
  // cobros se recarga, que es cuando entro una venta.
  const [resumen, setResumen] = useState<ResumenDelComercio | null | undefined>(undefined);
  const [intentoResumen, setIntentoResumen] = useState(0);
  // El cobro reciente abierto en su detalle.
  const [abierto, setAbierto] = useState<MovimientoDelComercio | null>(null);

  useEffect(() => {
    const api = getApiLayer().qrPayments;
    if (!api) return;
    let cancelled = false;
    void Promise.resolve()
      .then(() => api.getMerchantSummary(merchant.id))
      .then((res) => {
        if (!cancelled) setResumen(res.success && res.data ? res.data : null);
      })
      .catch(() => {
        if (!cancelled) setResumen(null);
      });
    return () => { cancelled = true; };
  }, [merchant.id, payments, intentoResumen]);

  useEffect(() => {
    if (!canSeeBalance) return; // the endpoint is owner/manager-only
    let cancelled = false;
    void (async () => {
      const api = getApiLayer().qrPayments;
      if (!api) return;
      const res = await api.getMerchantBalance(merchant.id, ccy);
      if (!cancelled && res.success && typeof res.data === 'number') setBalance(res.data);
    })();
    return () => { cancelled = true; };
  }, [merchant.id, ccy, payments, canSeeBalance]);

  // The charge sheet composes from the catalog and can pin a location; both
  // load when the sheet opens so the lists are fresh.
  useEffect(() => {
    if (!showCharge) return;
    let cancelled = false;
    void (async () => {
      const api = getApiLayer().qrPayments;
      if (!api) return;
      const [cRes, lRes, mRes] = await Promise.all([
        api.getCatalog(merchant.id),
        api.getLocations(merchant.id),
        // Si no se puede leer, la hoja cobra como siempre: solo con KiramoPay.
        Promise.resolve()
          .then(() => api.getPaymentMethods(merchant.id))
          .catch(() => null),
      ]);
      if (cancelled) return;
      if (cRes.success && cRes.data) setCatalog(cRes.data.filter((c) => c.active));
      if (lRes.success && lRes.data) setLocations(lRes.data.filter((l) => l.active));
      setMedios(mRes?.success && mRes.data ? mRes.data : null);
    })();
    return () => { cancelled = true; };
  }, [showCharge, merchant.id]);

  // El rotulo del mostrador se carga una vez y se muestra siempre: la pantalla
  // abre con el QR ya puesto, sin paso previo.
  useEffect(() => {
    if (!showCharge) return;
    let cancelled = false;
    void (async () => {
      const api = getApiLayer().qrPayments;
      if (!api) return;
      const res = await api.getMerchantCode(merchant.id, { locationId: locationId || undefined, currency: ccy });
      if (cancelled) return;
      if (res.success && res.data) {
        setCode(res.data);
        setSedeDelRotulo(locationId);
      } else setError(mensajeDelRechazoDelCobro(t, res.error, 'merchant_qr_error'));
    })();
    return () => { cancelled = true; };
  }, [showCharge, merchant.id, locationId, ccy, t]);

  // "Ya entro": con la pantalla del cobro abierta se pregunta por su estado
  // cada pocos segundos. El aviso por WebSocket llega igual y es mas rapido;
  // esto es el respaldo por si el socket esta caido, que es cuando un mostrador
  // mas lo necesita.
  useEffect(() => {
    if (!showCharge || !cobro || cobro.status !== 'pending') return;
    const api = getApiLayer().qrPayments;
    if (!api) return;
    const timer = setInterval(() => {
      void (async () => {
        const res = await api.getCharge(cobro.id);
        if (res.success && res.data && res.data.status !== cobro.status) {
          setCobro(res.data);
          if (res.data.status === 'paid') onReload();
        }
      })();
    }, 5000);
    return () => clearInterval(timer);
  }, [showCharge, cobro, onReload]);

  const verified = merchant.verificationStatus === 'verified';
  // Cada cobro trae su moneda; rotularlo todo con el simbolo de la moneda base
  // de la aplicacion convertia un cobro en dolares en uno en colones a la vista.
  //
  // El formateo sale de utils/money y no de un `symbol + toFixed(2)` local: ese
  // atajo perdia el separador de miles, asi que el panel mostraba ₡125000.00
  // donde el resto de la aplicacion muestra ₡125,000.00. La regla de los miles
  // con coma la pidio el dueno para TODOS los montos.
  const money = (v: number, moneda?: string) =>
    formatMoney(v, (moneda || ccy) as CurrencyCode, { decimals: 2 });
  const SIN_DATO = '—';

  // Las ventas de hoy por moneda, la moneda base primero. Cada moneda en su
  // linea: colones y dolares no se suman. Sin respuesta del servidor no hay
  // cifra, y no se inventa un cero.
  const hoy = resumen?.periods.find((p) => p.period === 'today');
  const ventasDeHoy = hoy ? ventasDelPeriodo(hoy, ccy) : null;
  const sinResumen = resumen === null;

  // Lightning se ofrece solo con la bandera abierta y la billetera conectada,
  // y solo sobre un cobro con monto que sigue pendiente.
  const lightningListo = !!medios?.lightningHabilitado && !!medios.lightningAddress;
  const conLightning = lightningListo && cobro?.status === 'pending' && medio === 'lightning';

  // El panel de Lightning supo que el cobro ya no esta pendiente: se lee de nuevo.
  const releerCobro = async () => {
    const api = getApiLayer().qrPayments;
    if (!api || !cobro) return;
    const actual = await api.getCharge(cobro.id);
    if (actual.success && actual.data) {
      setCobro(actual.data);
      if (actual.data.status === 'paid') onReload();
    }
  };

  const cartItems = catalog.filter((c) => (cart[c.id] ?? 0) > 0);
  const cartTotal = cartItems.reduce((s, c) => s + c.price * (cart[c.id] ?? 0), 0);
  const setQty = (id: string, delta: number) =>
    setCart((prev) => {
      const next = Math.max(0, (prev[id] ?? 0) + delta);
      return { ...prev, [id]: next };
    });

  // Cobrar un monto ya no crea una identidad: emite un COBRO contra el rotulo.
  // Si ya hay uno en curso, lo reemplaza — y si ese ya se pago, el servidor lo
  // dice y no se emite ninguno, que es lo que impide pedir el pago dos veces.
  const charge = async () => {
    const api = getApiLayer().qrPayments;
    if (!api || generating || !code) return;
    const fromCart = cartTotal > 0;
    const amt = fromCart ? cartTotal : parseFloat(amount);
    if (!Number.isFinite(amt) || amt <= 0) return;
    setGenerating(true);
    setError('');
    const note = fromCart
      ? cartItems.map((c) => `${cart[c.id]}x ${c.name}`).join(', ')
      : undefined;
    const res = await api.createCharge({
      qrCodeId: code.id,
      amount: amt,
      note,
      channel: 'counter',
      replaces: cobro?.status === 'pending' ? cobro.id : undefined,
    });
    setGenerating(false);
    if (res.success && res.data) {
      setCobro(res.data);
      setAmount('');
      setCart({});
      return;
    }
    setError(mensajeDelRechazoDelCobro(t, res.error, 'merchant_qr_error'));
    if (res.error?.code === 'COBRO_YA_PAGADO') {
      // La pantalla estaba atrasada: la venta ya entro.
      const actual = await api.getCharge(cobro?.id ?? '');
      if (actual.success && actual.data) setCobro(actual.data);
      onReload();
    }
  };

  // Cancelar el cobro en curso. Sobre uno ya pagado NO dice "cancelado".
  const cancelarCobro = async () => {
    const api = getApiLayer().qrPayments;
    if (!api || !cobro) return;
    setError('');
    const res = await api.cancelCharge(cobro.id);
    if (res.success) {
      setCobro(null);
      setMedio('kiramopay');
      return;
    }
    setError(mensajeDelRechazoDelCobro(t, res.error, 'merchant_qr_error'));
    if (res.error?.code === 'COBRO_YA_PAGADO') {
      const actual = await api.getCharge(cobro.id);
      if (actual.success && actual.data) setCobro(actual.data);
      onReload();
    }
  };

  // Siguiente cliente: limpia la venta y deja el mostrador listo, con el rotulo
  // intacto. El codigo del mostrador NO se descarta nunca.
  const siguienteCliente = () => {
    setCobro(null);
    setMedio('kiramopay');
    setAmount('');
    setCart({});
    setError('');
    onReload();
  };

  const closeCharge = () => {
    setShowCharge(false);
    setMedio('kiramopay');
    setAmount('');
    setCart({});
    setError('');
    onReload();
  };

  const withdraw = async () => {
    const api = getApiLayer().qrPayments;
    const val = parseFloat(wdAmount);
    if (!api || withdrawing || !(val > 0)) return;
    setWithdrawing(true);
    setWdError('');
    const llave = llaveDelRetiro(`${merchant.id}|${val}|${ccy}`);
    const res = await api.withdrawMerchant(merchant.id, val, ccy, llave);
    setWithdrawing(false);
    if (res.success) {
      // El retiro salio, o ya estaba hecho: el siguiente es otro y lleva otra
      // llave.
      soltarIntento(persona, ambitoDelRetiro, llave);
      setShowWithdraw(false);
      setWdAmount('');
      // La repeticion: el servidor contesto con un retiro que YA estaba hecho
      // bajo esta llave, sea el reintento tras un corte o un segundo retiro
      // igual hecho a proposito. Esta vez no se movio nada, y se dice.
      setRetiroYaHecho(res.data?.repetida === true);
      onReload();
    } else {
      const code = res.error?.code ?? '';
      // La llave ya es de otro retiro: el siguiente intento necesita otra.
      if (code === 'LLAVE_REUTILIZADA') soltarIntento(persona, ambitoDelRetiro, llave);
      // Cada rechazo por su codigo; uno que no se conoce cae al generico,
      // nunca al texto del servidor.
      setWdError(
        mensajeDeRechazo(
          res.error,
          CLAVES_DEL_RECHAZO_DEL_RETIRO,
          'business_err_retiro_fallido',
          t,
        ),
      );
    }
  };

  return (
    <div className="pb-24 pt-4 px-4 space-y-5">
      {/* Verification banner — the backend blocks collecting until verified. */}
      {!verified && (
        <div className="rounded-2xl p-4 bg-[var(--color-warning-soft)] border border-[var(--color-warning)]/30">
          <div className="flex items-start gap-3">
            <Icons.Shield size={20} className="text-[var(--color-warning)] shrink-0 mt-0.5" />
            <div className="min-w-0">
              <p className="font-bold uv-text-primary text-sm">
                {t(`merchant_status_${merchant.verificationStatus}` as Parameters<typeof t>[0])}
              </p>
              <p className="text-xs uv-text-secondary mt-0.5">
                {merchant.verificationStatus === 'rejected' && merchant.rejectionReason
                  ? merchant.rejectionReason
                  : t('merchant_status_pending_help')}
              </p>
            </div>
          </div>
        </div>
      )}

      {/* Hero: the till for owner/manager; today's sales for a cashier (the
          shop balance is not theirs to see). */}
      <div className="relative overflow-hidden uv-gradient-brand rounded-3xl p-6 text-white uv-shadow-floating">
        <div
          className="absolute -right-12 -bottom-12 w-40 h-40 rounded-full opacity-30 pointer-events-none"
          style={{ background: 'radial-gradient(closest-side, rgba(255,255,255,0.5), transparent)' }}
        />
        {canSeeBalance ? (
          <>
            <span className="relative text-xs font-semibold text-white/70">
              {t('business_balance')}
            </span>
            <div className="relative text-3xl font-black mt-1 tabular-nums">
              {balance === null ? '—' : money(balance)}
            </div>
            {/* Las ventas de hoy ya estan en la seccion "Ventas" de abajo, que se
                muestra a todos los roles: repetirlas aqui las contaba dos veces. */}
            {isOwner && (
              <button
                onClick={() => { setWdError(''); setRetiroYaHecho(false); setShowWithdraw(true); }}
                disabled={!balance}
                className="relative mt-4 w-full bg-white/15 text-white h-11 rounded-xl font-bold flex items-center justify-center gap-2 border border-white/20 backdrop-blur-sm active:scale-[0.98] transition-transform disabled:opacity-50"
              >
                <Icons.ArrowDownLeft size={18} />
                {t('business_withdraw')}
              </button>
            )}
          </>
        ) : (
          <>
            <span className="relative text-xs font-semibold text-white/70">
              {t('business_sales_today')}
            </span>
            <div className="relative text-3xl font-black mt-1 mb-1 tabular-nums">
              {sinResumen ? SIN_DATO : ventasDeHoy ? money(ventasDeHoy[0].gross, ventasDeHoy[0].currency) : (
                <span aria-hidden="true" className="inline-block h-8 w-36 rounded bg-white/20 animate-pulse align-middle" />
              )}
            </div>
            <div className="relative text-white/70 text-sm">
              {sinResumen
                ? t('business_sales_summary_failed')
                : ventasDeHoy
                  ? `${conteoConPlural(t, 'business_charges_count', ventasDeHoy[0].count)} · ${t('business_cashier_hint')}`
                  : t('loading')}
            </div>
          </>
        )}
      </div>

      {/* El retiro que ya estaba hecho. La region viva existe siempre, vacia o
          no: un lector de pantalla solo anuncia cambios en una region que ya
          estaba en el documento. Vacia queda fuera del flujo (sr-only), para
          no sumar otro hueco entre la tarjeta del saldo y el boton de cobrar. */}
      <div role="status" aria-live="polite" className={retiroYaHecho ? undefined : 'sr-only'}>
        {retiroYaHecho && (
          <div className="flex items-start gap-2.5 rounded-2xl uv-surface-2 p-3 pr-1.5 animate-fade-in-scale">
            <Icons.CheckCircle size={18} aria-hidden="true" className="shrink-0 mt-0.5 text-[var(--color-success)]" />
            <p className="min-w-0 flex-1 text-sm uv-text-primary">{t('business_withdraw_ya_hecho')}</p>
            <button
              type="button"
              onClick={() => setRetiroYaHecho(false)}
              aria-label={t('close')}
              className="shrink-0 -my-1.5 w-11 h-11 flex items-center justify-center rounded-full uv-text-muted hover:bg-[var(--color-surface-muted)] dark:hover:bg-[var(--color-surface-muted-dark)] transition-colors"
            >
              <Icons.X size={16} aria-hidden="true" />
            </button>
          </div>
        )}
      </div>

      {/* Primary action */}
      <Button onClick={() => setShowCharge(true)} disabled={!verified} size="lg" fullWidth leftIcon={<Icons.QrCode size={20} />}>
        {t('merchant_generate_qr')}
      </Button>

      {/* Ventas de hoy, de 7 dias y del mes, que cuenta el servidor. Antes habia
          aqui la suma de los ultimos 50 cobros: una cifra sin periodo que
          cambiaba con la cantidad de ventas y no decia de cuando era. */}
      <VentasDelNegocio
        resumen={resumen}
        monedaBase={ccy}
        esDelNegocio={canSeeBalance}
        onReintentar={() => { setResumen(undefined); setIntentoResumen((n) => n + 1); }}
      />

      {/* Recent movements */}
      <div>
        <h3 className="text-xs font-semibold uv-text-muted mb-2">{t('business_movements')}</h3>
        {paymentsFailed ? (
          <div className="space-y-2">
            <p className="text-sm uv-text-muted">{t('business_sales_load_failed')}</p>
            <button
              type="button"
              onClick={onReload}
              className="w-full rounded-xl border border-[var(--color-border)] dark:border-[var(--color-border-dark)] py-2 text-sm font-bold uv-text-primary"
            >
              {t('error_retry')}
            </button>
          </div>
        ) : payments.length === 0 ? (
          <p className="text-sm uv-text-muted">{t('merchant_history_empty')}</p>
        ) : (
          <div className="uv-surface-1 rounded-2xl uv-shadow-soft divide-y divide-[var(--color-border)] dark:divide-[var(--color-border-dark)] overflow-hidden">
            {payments.slice(0, 5).map((p) => (
              <MovimientoFila key={p.id} movimiento={movimientoDeCobro(p)} tzOffsetMin={new Date().getTimezoneOffset()} onAbrir={setAbierto} conFecha />
            ))}
          </div>
        )}
      </div>

      <DetalleDeMovimiento movimiento={abierto} tzOffsetMin={new Date().getTimezoneOffset()} onClose={() => setAbierto(null)} />

      {/* Withdraw to the owner's personal wallet */}
      <BottomSheet isOpen={showWithdraw} onClose={() => setShowWithdraw(false)} title={t('business_withdraw')}>
        <div className="space-y-4">
          <p className="text-sm uv-text-muted">{t('business_withdraw_hint')}</p>
          <div className="flex items-center gap-2">
            <span className="text-3xl font-bold uv-text-primary">{symbol}</span>
            <CampoMonto
              value={wdAmount}
              onChange={setWdAmount}
              placeholder="0.00"
              className="flex-1 text-3xl font-bold bg-transparent outline-none uv-text-primary placeholder-gray-300"
            />
          </div>
          <div className="flex justify-between text-sm">
            <span className="uv-text-muted">{t('business_balance')}</span>
            <button
              onClick={() => setWdAmount(String(balance ?? 0))}
              className="font-semibold text-[var(--color-primary)] dark:text-[var(--color-primary-light)] tabular-nums"
            >
              {balance === null ? '—' : money(balance)}
            </button>
          </div>
          {wdError && <p className="text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-sm" aria-live="polite">{wdError}</p>}
          <Button
            onClick={withdraw}
            loading={withdrawing}
            disabled={withdrawing || !(parseFloat(wdAmount) > 0) || parseFloat(wdAmount) > (balance ?? 0)}
            size="lg"
            fullWidth
          >
            {withdrawing ? t('processing') : t('business_withdraw')}
          </Button>
        </div>
      </BottomSheet>

      {/* Hoja de cobro. El QR del mostrador esta SIEMPRE arriba; cobrar un
          monto no lo reemplaza, emite un cobro con su propio codigo. */}
      <BottomSheet isOpen={showCharge} onClose={closeCharge} title={t('merchant_generate_qr')}>
        <div className="space-y-4">
          {/* ── El rotulo ─────────────────────────────────────────────── */}
          <div className="flex flex-col items-center gap-2">
            <span className="text-[11px] font-semibold text-[var(--color-primary)] dark:text-[var(--color-primary-light)]">
              {cobro ? t('qr_cobrando').replace('{amount}', money(cobro.amount, cobro.currency)) : t('qr_rotulo_mostrador')}
            </span>
            {lightningListo && cobro?.status === 'pending' && <SelectorDeMedio medio={medio} onCambio={setMedio} />}
            {conLightning && cobro ? (
              <PanelLightning key={cobro.id} cobro={cobro} onCobroDesactualizado={() => void releerCobro()} />
            ) : (
              <div ref={qrRef} className="bg-white p-4 rounded-2xl border border-gray-200 [&>svg]:h-auto [&>svg]:w-50">
                {/* El codigo mide en unidades de espaciado: en una pantalla baja se encoge con la hoja (index.css, .kp-hoja) junto con su margen blanco. */}
                {code || cobro ? (
                  <QRCodeSVG value={(cobro ?? code)!.qrData} size={200} />
                ) : (
                  <div className="w-[200px] h-[200px] flex items-center justify-center">
                    <div className="w-8 h-8 border-2 border-[var(--color-primary)] border-t-transparent rounded-full animate-spin" />
                  </div>
                )}
              </div>
            )}

            {cobro?.status === 'paid' ? (
              <div className="flex items-center gap-2 uv-chip-success px-3 py-1.5 rounded-full" role="status">
                <Icons.Check size={16} />
                <span className="text-sm font-bold">
                  {cobro.paidVia === 'lightning' ? t('qr_pagado_lightning') : t('qr_pagado')}
                </span>
              </div>
            ) : cobro ? (
              // Con Lightning manda el plazo del precio, que el panel ya dice.
              !conLightning && (
                <p className="text-xs uv-text-muted">
                  {t('qr_vence_en').replace('{tiempo}', textoDeDuracion(minutosParaVencer(cobro.expiresAt), t))}
                </p>
              )
            ) : (
              <p className="text-sm uv-text-muted text-center max-w-[280px]">{t('qr_rotulo_ayuda')}</p>
            )}

            {/* La imagen lleva el QR que se ve, con el nombre del COMERCIO (el que
                ven los clientes; no la razon social ni el del dueno). El rotulo
                fijo dice el comercio y la sede; un cobro, el monto grande y el
                comercio debajo. Solo se ofrece un QR que todavia sirve. */}
            {!conLightning && (cobro ? cobro.status === 'pending' : !!code) && (
              <BotonCompartirQr
                key={(cobro ?? code)!.qrData}
                contenedor={qrRef}
                titulo={cobro ? money(cobro.amount, cobro.currency) : merchant.name}
                subtitulo={cobro ? merchant.name : locations.find((l) => l.id === sedeDelRotulo)?.name}
                pie={t('qr_card_pie')}
                nombreArchivo={cobro ? 'kiramopay-cobro.png' : 'kiramopay-comercio.png'}
              />
            )}

            {/* SINPE Movil no pasa por KiramoPay: solo el numero, y que se
                confirma en el banco. Nunca un "pagado" por algo que no se ve. */}
            {medios?.sinpeMovil && cobro?.status !== 'paid' && !conLightning && (
              <p className="max-w-[300px] text-center text-xs leading-relaxed uv-text-secondary">
                {rellenar(t('ln_sinpe_movil'), { numero: sinpeMovilLegible(medios.sinpeMovil) })}
              </p>
            )}
          </div>

          {cobro?.status === 'paid' ? (
            <Button onClick={siguienteCliente} size="lg" fullWidth>{t('qr_siguiente_cliente')}</Button>
          ) : (
            <>
              {/* Compose from the catalog when the shop keeps one; the manual
                  amount below still works when the cart is empty. */}
              {catalog.length > 0 && (
                <div>
                  <label className="text-sm font-medium uv-text-secondary block mb-2">{t('business_catalog')}</label>
                  <div className="uv-surface-1 rounded-2xl divide-y divide-[var(--color-border)] dark:divide-[var(--color-border-dark)] overflow-hidden max-h-52 overflow-y-auto overscroll-contain">
                    {catalog.map((c) => (
                      <div key={c.id} className="flex items-center justify-between gap-3 px-4 py-2.5">
                        <div className="min-w-0">
                          <p className="text-sm font-semibold uv-text-primary truncate">{c.name}</p>
                          <p className="text-[11px] uv-text-muted tabular-nums">{money(c.price)}</p>
                        </div>
                        <div className="flex items-center gap-2 shrink-0">
                          <button
                            onClick={() => setQty(c.id, -1)}
                            disabled={!(cart[c.id] ?? 0)}
                            aria-label={`- ${c.name}`}
                            className="w-8 h-8 rounded-lg border border-[var(--color-border)] dark:border-[var(--color-border-dark)] flex items-center justify-center disabled:opacity-40"
                          >
                            <Icons.Minus size={14} />
                          </button>
                          <span className="w-5 text-center text-sm font-bold uv-text-primary tabular-nums">{cart[c.id] ?? 0}</span>
                          <button
                            onClick={() => setQty(c.id, 1)}
                            aria-label={`+ ${c.name}`}
                            className="w-8 h-8 rounded-lg border border-[var(--color-border)] dark:border-[var(--color-border-dark)] flex items-center justify-center"
                          >
                            <Icons.Plus size={14} />
                          </button>
                        </div>
                      </div>
                    ))}
                  </div>
                  {cartTotal > 0 && (
                    <div className="flex justify-between text-sm mt-2 px-1">
                      <span className="uv-text-muted">{t('business_charge_total')}</span>
                      <span className="font-bold uv-text-primary tabular-nums">{money(cartTotal)}</span>
                    </div>
                  )}
                </div>
              )}

              {cartTotal === 0 && (
                <>
                  <label className="text-sm font-medium uv-text-secondary block">{t('merchant_qr_amount')}</label>
                  <div className="flex items-center gap-2">
                    <span className="text-3xl font-bold uv-text-primary">{symbol}</span>
                    <CampoMonto
                      value={amount}
                      onChange={setAmount}
                      placeholder="0.00"
                      className="flex-1 text-3xl font-bold bg-transparent outline-none uv-text-primary placeholder-gray-300"
                    />
                  </div>
                  <p className="text-xs uv-text-muted">{t('merchant_qr_amount_hint')}</p>
                </>
              )}

              {locations.length > 0 && !cobro && (
                <div>
                  <label className="text-sm font-medium uv-text-secondary block mb-1.5">{t('business_charge_location')}</label>
                  <select
                    value={locationId}
                    onChange={(e) => setLocationId(e.target.value)}
                    className="w-full px-3 py-2.5 rounded-xl border border-[var(--color-border)] dark:border-[var(--color-border-dark)] bg-transparent outline-none focus:border-[var(--color-primary)]"
                  >
                    <option value="">—</option>
                    {locations.map((l) => (
                      <option key={l.id} value={l.id}>{l.name}</option>
                    ))}
                  </select>
                </div>
              )}

              {error && <p className="text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-sm" aria-live="polite">{error}</p>}

              <Button
                onClick={charge}
                loading={generating}
                disabled={generating || !code || !(cartTotal > 0 || parseFloat(amount) > 0)}
                size="lg"
                fullWidth
              >
                {generating ? t('loading') : cobro ? t('qr_cambiar_monto') : t('qr_cobrar_monto')}
              </Button>

              {cobro && (
                <button
                  onClick={cancelarCobro}
                  className="w-full py-3 rounded-xl border border-[var(--color-border)] dark:border-[var(--color-border-dark)] uv-text-secondary font-bold"
                >
                  {t('qr_cancelar_cobro')}
                </button>
              )}
            </>
          )}
        </div>
      </BottomSheet>
    </div>
  );
};
