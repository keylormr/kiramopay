
import React, { useState, useEffect, useRef } from 'react';
import { useApp } from '@/hooks/useApp';
import { Icons, IconosLinea } from '../../components/Icons';
import { BotonDeRevision, BotonSecundarioDeRevision, CaraDeRevision, CifraGrande, FilasDeRevision, type FilaDeRevision } from '@/components/envio/PiezasDeRevision';
import { formatMoney, type CurrencyCode } from '@/utils/money';
import { partesDelMonto } from '@/utils/partesDelMonto';
import { iniciales } from '@/utils/arteDelMovimiento';
import { Bandera } from '../../components/Bandera';
import { LogoCripto, tieneLogoCripto } from '../../components/LogoCripto';
import { BottomSheet } from '../../components/BottomSheet';
import { BotonCompartirQr } from '../../components/BotonCompartirQr';
import { MfaChallengeSheet } from '../../components/MfaChallengeSheet';
import { QrScannerPanel } from '../../components/QrScannerPanel';
import { HelpButton } from '../../components/HelpSheet';
import { GraficoArea } from '../../components/GraficoArea';
import { CampoMonto } from '../../components/CampoMonto';
import { Button } from '../../components/ui';
import { Transaction, SinpeContact } from '../../types';
import { QRCodeSVG } from 'qrcode.react';
import { useLanguage } from '../../i18n/LanguageContext';
import { getApiLayer, MFA_REQUIRED } from '@/api';
import { refreshAccounts, refreshSinpe, refreshTransactions } from '@/services/dataSync';
import { llaveDelIntento, soltarIntento } from '@/services/intentoPendiente';
import { mensajeDeRechazo } from '@/i18n/mensajesDeError';
import { CLAVES_DEL_RECHAZO_SINPE, CLAVE_GENERICA_DEL_ENVIO } from '@/views/sinpe/rechazosDelEnvio';
import { useNotificationStore } from '@/stores/notification.store';
import type { QRPaymentCode, QRPayment, QRCharge, ResolvedQR } from '@/api/repositories/qrpayment.repository';
import {
  CLAVES_DEL_RECHAZO_DEL_PAGO,
  PAGO_SIN_CONFIRMAR,
  codigoDeCobroCerrado,
  mensajeDeCobro,
  mensajeDelRechazoDelCobro,
  minutosParaVencer,
  textoDeDuracion,
} from '@/utils/erroresQr';
import { rellenar } from '@/utils/planes';
import { nombreDeCuenta } from '@/utils/nombreDeCuenta';
import { TransactionDetailSheet } from '@/components/TransactionDetailSheet';
import { tryParseContactQr, type ContactQrPayload } from '@/utils/contactQr';
import { normalizarTelefonoCR, formatearTelefonoCR, mismoTelefonoCR } from '@/utils/telefono';
import { esCodigoDeKiramoPay, parsearQrKiramo } from '@/utils/qrKiramo';
import { avisoDeHomonimo, evaluarContactoEscaneado } from '@/utils/contactoEscaneado';
import { coincideConElRegistrado } from '@/utils/nombreDelDestinatario';
import { useDestinatarioRegistrado } from '@/hooks/useDestinatarioRegistrado';
import { useMercadoDisponible } from '@/hooks/useMercadoDisponible';
import { AvisoDelDestinatario, LineaDelDestinatario } from '@/components/DestinatarioRegistrado';
import { BannerInicio } from '@/components/home/BannerInicio';
import { ErrorALaVista } from '@/components/ErrorALaVista';
import { useGastoDelMes } from './useGastoDelMes';
import { TarjetaDeSaldo } from '@/components/home/TarjetaDeSaldo';
import { ActividadReciente } from '@/components/home/ActividadReciente';
import { Icono3D, Ilustracion3D } from '@/components/arte3d/Arte3D';
import type { NombreIcono3D } from '@/components/arte3d/catalogo';
import { useCryptoStore } from '@/stores/crypto.store';
import { useSettingsStore } from '@/stores/settings.store';
import { useClaseDeVentana } from '@/navegacion/NavegacionAdaptable';

type QRCurrency = 'BTC' | 'ETH' | 'CRC' | 'USD';

/**
 * Lo que el carrusel de Cuentas deja a cada lado de las tarjetas para que no
 * recorte la sombra de la cuenta elegida.
 *
 * El carrusel se desplaza de lado (overflow-x: auto) y un contenedor que se
 * desplaza recorta todo lo que sale de su caja, tambien hacia arriba y hacia
 * abajo. La cuenta elegida lleva --shadow-primary (0 8px 20px): la sombra se
 * extiende 20 px a cada lado, 12 hacia arriba y 28 hacia abajo, y quedaba
 * cortada en el borde de la tarjeta como un rectangulo azul palido. Es el mismo
 * defecto de BottomSheet y se resuelve igual: relleno del tamano de la sombra y
 * un margen negativo igual de grande, para que el Inicio no se mueva.
 *
 * Arriba cabe en el hueco de 12 px que deja el titulo (mb-3); abajo, en el
 * relleno de 8 px que el carrusel ya tenia (pb-2) mas el hueco entre secciones
 * (24 px). Los lados sobresalen hacia el relleno de la pantalla (px-4); la
 * pantalla principal recorta lo que pasa del borde (overflow-x-hidden).
 */
const HOLGURA_SOMBRA_CARRUSEL = { lado: 20, arriba: 12, abajo: 28 } as const;
/** Lo que el carrusel ya dejaba bajo las tarjetas (pb-2): se conserva. */
const RELLENO_BAJO_EL_CARRUSEL = 8;

interface HomeViewProps {
  onViewAllTransactions?: () => void;
  onOpenAnalytics?: () => void;
  onOpenSavings?: () => void;
  onOpenSplitPay?: () => void;
  onOpenLoyalty?: () => void;
  onOpenAssistant?: () => void;
  onOpenMarketplace?: () => void;
  onOpenCards?: () => void;
  onOpenPlans?: () => void;
  onOpenCrypto?: () => void;
  onNavigateToSinpe?: (tab?: 'send' | 'receive') => void;
}

export const HomeView: React.FC<HomeViewProps> = ({ onViewAllTransactions, onOpenAnalytics, onOpenSavings, onOpenSplitPay, onOpenLoyalty, onOpenAssistant, onOpenMarketplace, onOpenCards, onOpenPlans, onOpenCrypto, onNavigateToSinpe }) => {
  const { state, dispatch } = useApp();
  const { t } = useLanguage();
  const mercadoDisponible = useMercadoDisponible();
  const gastoMes = useGastoDelMes(state.transactions, state.baseCurrency || 'CRC');

  // Los movimientos se refrescan solos cuando llega una notificación en vivo
  // (WebSocket): dinero que entra o sale aparece en la lista sin que el
  // usuario tenga que salir y volver. Diferido al próximo tick para no
  // disparar trabajo síncrono dentro del efecto.
  const ultimaNotificacion = useNotificationStore((s) => s.notifications[0]?.id);
  useEffect(() => {
    if (!ultimaNotificacion) return;
    const timer = setTimeout(() => {
      refreshTransactions().catch(() => {});
      refreshAccounts().catch(() => {});
    }, 0);
    return () => clearTimeout(timer);
  }, [ultimaNotificacion]);

  // Sheet States
  const [activeSheet, setActiveSheet] = useState<'none' | 'addMoney' | 'addAccount' | 'txDetail' | 'scanner' | 'scanResult' | 'cobrar' | 'enviarA'>('none');
  const [selectedTx, setSelectedTx] = useState<Transaction | null>(null);
  // A scanned QR may be a contact (added to the list) instead of a payment.
  const [scannedContact, setScannedContact] = useState<ContactQrPayload | null>(null);
  // El nombre de ese contacto repite el de uno guardado con OTRO numero y la
  // persona ya confirmo que el numero es el correcto. Se suelta con cada QR nuevo.
  const [homonimoConfirmado, setHomonimoConfirmado] = useState(false);
  // Confirmacion APARTE del homonimo: confirmar uno no aprueba el otro aviso.
  const [nombreConfirmado, setNombreConfirmado] = useState(false);
  // Aviso del escaner cuando el codigo leido no sirve para este flujo (p. ej.
  // el propio QR del usuario): el escaner sigue encendido, igual que en SINPE.
  const [scanError, setScanError] = useState('');

  // Envio directo al escanear el QR de una persona: escanear -> monto ->
  // enviar. Antes escanear solo agregaba el contacto y habia que ir a
  // buscarlo a SINPE para transferirle; ahora la transferencia ES el flujo.
  const [envioMonto, setEnvioMonto] = useState('');
  const [envioNota, setEnvioNota] = useState('');
  const [enviando, setEnviando] = useState(false);
  const [envioError, setEnvioError] = useState('');
  const [envioListo, setEnvioListo] = useState(false);
  // El servidor contesto con un envio que ya estaba hecho bajo la llave: la
  // hoja no lo celebra como uno nuevo.
  const [envioYaHecho, setEnvioYaHecho] = useState(false);
  const [contactoGuardado, setContactoGuardado] = useState(false);
  const [showEnvioMfa, setShowEnvioMfa] = useState(false);
  // La llave del envio que espera el segundo factor: cancelarlo suelta esa y
  // no otra que siga pendiente.
  const [llaveDelMfa, setLlaveDelMfa] = useState('');

  // "Cobrar con QR" — genera un QR de cobro REAL via la API (riel QR del backend,
  // contabilizado en el ledger). Generar el codigo no mueve dinero; el pago
  // ocurre cuando alguien lo escanea (scanAndPay). Inspirado en el modelo
  // China/Pix: cobrar por QR, sin datafono.
  const [cobrarAmount, setCobrarAmount] = useState('');
  const [cobrarCode, setCobrarCode] = useState<QRPaymentCode | null>(null);
  // El cobro con monto es una fila aparte del codigo permanente: el rotulo se
  // queda intacto debajo y el monto viaja en su propio QR.
  const [cobrarCharge, setCobrarCharge] = useState<QRCharge | null>(null);
  // Lo que el servidor dice del codigo escaneado: sobre todo, A QUIEN se le
  // paga. La hoja de pago no lo mostraba nunca, y con un codigo pegado en un
  // mostrador el fraude es tapar el de uno con el de otro.
  const [resuelto, setResuelto] = useState<ResolvedQR | null>(null);
  const [resolviendo, setResolviendo] = useState(false);
  // El servidor no pudo verificar el codigo (se cayo, no hubo red): no es un
  // codigo malo, y la hoja ofrece volver a preguntar. Cada toque de Reintentar
  // sube el contador y vuelve a correr la consulta.
  const [resolverFallo, setResolverFallo] = useState(false);
  // El servidor contesto que ese codigo no se puede pagar (no existe, fue
  // retirado): la hoja dice el motivo y no ofrece pagar.
  const [codigoRechazado, setCodigoRechazado] = useState(false);
  const [intentoResolver, setIntentoResolver] = useState(0);
  // Nonce del pago de MONTO ABIERTO. Vive en un ref y NO se acuna dentro del
  // adaptador: el cliente reintenta la peticion entera tras un refresh
  // silencioso de 401, y ese reintento tiene que llevar el mismo nonce.
  const idemPagoRef = useRef('');
  // El recuadro del QR de cobrar: de ahi sale la imagen que se comparte.
  const qrCobrarRef = useRef<HTMLDivElement>(null);
  const [cobrarLoading, setCobrarLoading] = useState(false);
  const [cobrarError, setCobrarError] = useState('');


  // Scanner / pay-by-QR states. The scanner reads a real QR via the camera
  // (or manual entry) and pays it through the backend QR rail (scanAndPay),
  // which moves money atomically on the ledger.
  const [scannedQrData, setScannedQrData] = useState<string | null>(null);
  const [paymentAmount, setPaymentAmount] = useState('');
  const [payLoading, setPayLoading] = useState(false);
  const [payError, setPayError] = useState('');
  const [payResult, setPayResult] = useState<QRPayment | null>(null);
  // Desde ₡100.000 el servidor pide el segundo factor (428 MFA_REQUIRED), igual
  // que en SINPE. Antes la hoja solo mostraba el motivo y el pago quedaba
  // imposible de completar: ahora pide el codigo y reintenta el MISMO pago.
  const [showPagoMfa, setShowPagoMfa] = useState(false);

  // Un cobro que ya no se puede pagar (pagado, cancelado, vencido o
  // reemplazado) se avisa al abrir la hoja, con el estado que /qr/resolve ya
  // trae. Un codigo de monto abierto no tiene estado de cobro: decide el
  // servidor al pagar.
  const cobroCerrado = resuelto?.chargeId ? codigoDeCobroCerrado(resuelto.status) : '';
  // Todavia no se sabe a quien se le paga: el servidor no ha contestado, o no se
  // pudo preguntarle (sin red). Sin saberlo no se paga; con el fallo se ofrece
  // Reintentar. Es DERIVADO y no un useState porque la consulta arranca en un
  // efecto, despues del primer pintado: un estado guardado dejaba un cuadro con
  // Pagar vivo antes de saber el destinatario. Un codigo rechazado tiene su
  // propia salida (solo Cerrar).
  const sinSaberAQuienSePaga = !!scannedQrData && !resuelto && !codigoRechazado;
  // Lo que llego en un QR no verifica el nombre que trae (ver contactoEscaneado).
  const evaluacionContacto = scannedContact
    ? evaluarContactoEscaneado(scannedContact, state.sinpeContacts)
    : null;
  // Como se llama, REGISTRADA en KiramoPay, la persona de ese telefono. Solo se
  // pregunta por un contacto que la persona no tenia guardado: el nombre de un
  // contacto guardado lo puso ella.
  const destinatario = useDestinatarioRegistrado(
    scannedContact && evaluacionContacto?.nombreSinVerificar ? scannedContact.phone : null,
  );
  const sinCuentaDelContacto = destinatario.fase === 'sin_cuenta';
  const nombreNoCoincide =
    destinatario.fase === 'registrado' && !!scannedContact && !coincideConElRegistrado(scannedContact.name, destinatario.nombre);
  // Hay un aviso de identidad sin confirmar (homonimo o nombre que no coincide),
  // o todavia no se sabe: mientras la consulta esta en curso ni se envia ni se
  // guarda (igual que Pagar espera a saber a quien se le paga). Si la consulta
  // falla se desbloquea sola: un fallo no es un aviso.
  const bloqueadoPorHomonimo =
    (!!evaluacionContacto?.homonimo && !homonimoConfirmado) ||
    (nombreNoCoincide && !nombreConfirmado) ||
    destinatario.fase === 'consultando';

  const formatCurrency = (amount: number, ccy: string) => {
    try {
      return new Intl.NumberFormat('en-US', { style: 'currency', currencyDisplay: 'narrowSymbol', currency: ccy }).format(amount);
    } catch {
      return `${amount} ${ccy}`;
    }
  };

  // Never let an empty accounts store crash the view (e.g. cleared browser data
  // or a store migration): fall back to a zero-balance placeholder account.
  const nombreDeQuienCobra = [state.user?.firstName, state.user?.lastName].filter(Boolean).join(' ') || t('app_name');
  const baseAccount = state.accounts.find(a => a.ccy === state.baseCurrency)
    || state.accounts[0]
    || {
      ccy: state.baseCurrency || 'CRC',
      balance: 0,
      symbol: state.baseCurrency === 'USD' ? '$' : '₡',
      // Cuenta sin pais: Bandera la dibuja como el banco en linea.
      flag: 'banco',
      iban: '',
      name: state.baseCurrency || 'CRC',
      type: 'fiat' as const,
      rateToUsd: state.baseCurrency === 'USD' ? 1 : undefined,
    };
  
  // El saldo total de la tarjeta principal: todas las cuentas en moneda,
  // llevadas a la moneda base con la tasa de cada una (utils/saldoTotal, el
  // mismo calculo del Perfil, dentro de TarjetaDeSaldo). Una tasa faltante deja
  // el total sin dato; antes se contaba como 1 y los colones valian dolares.
  const monedaDelSaldo = state.baseCurrency || 'CRC';
  const activosCripto = useCryptoStore((s) => s.assets);
  const saldoOculto = useSettingsStore((s) => s.saldoOculto);
  // En pantalla ancha la actividad tiene su propia columna y caben mas filas.
  const expandida = useClaseDeVentana() === 'expandida';
  const cuantosMovimientos = expandida ? 7 : 4;


  // Contacto ya guardado bajo ese numero, si lo hay. Mismo criterio que
  // SinpeView (buscarContactoPorTelefono/esMiPropioNumero): esta es una
  // SEGUNDA via para escanear el QR de un contacto y guardarlo, y tenia
  // que avisar igual que la primera en vez de dejar que "Agregar contacto"
  // duplique el alta o guarde el propio numero.
  const buscarContactoPorTelefono = (telefono: string): SinpeContact | undefined =>
    state.sinpeContacts.find((c) => mismoTelefonoCR(c.phone, telefono));

  const esMiPropioNumero = (telefono: string): boolean =>
    !!state.user?.phone && mismoTelefonoCR(telefono, state.user.phone);

  // Abre la hoja del escáner; la cámara la maneja QrScannerPanel.
  const startQRScan = () => {
    setScanError('');
    setActiveSheet('scanner');
  };

  // Un código leído aquí puede ser dos cosas distintas: un QR de contacto, que
  // agrega a alguien y nunca toca el riel de pago, o cualquier otro, que va al
  // flujo de cobro. Vale para la cámara y para el respaldo manual.
  const handleScannedCode = (raw: string): boolean | void => {
    const contact = tryParseContactQr(raw);
    if (contact) {
      // El propio QR no tiene destino posible (no se puede enviar dinero a
      // uno mismo): se avisa y el escaner sigue encendido, igual que en
      // SinpeView, en vez de abrir una hoja de envio sin sentido.
      if (esMiPropioNumero(contact.phone)) {
        setScanError(t('contact_own_number'));
        return false;
      }
      // Directo a "cuanto le envias": el gesto de escanear a una persona ES
      // querer transferirle (guardar el contacto queda como accion secundaria
      // dentro de la misma hoja). Un contacto YA guardado tambien abre este
      // flujo con normalidad -escanear a alguien conocido para pagarle de
      // nuevo es el caso comun-; lo que se bloquea es volver a "agregarlo".
      setScanError('');
      setScannedContact(contact);
      setHomonimoConfirmado(false);
      setNombreConfirmado(false);
      setEnvioMonto('');
      setEnvioNota('');
      setEnvioError('');
      setEnvioListo(false);
      setEnvioYaHecho(false);
      setContactoGuardado(false);
      setActiveSheet('enviarA'); // cerrar la hoja apaga la cámara
      return;
    }
    // Ni un contacto ni la forma de un codigo de KiramoPay (una URL, un QR de
    // otra app): se rechaza AQUI, con el escaner encendido, en vez de abrir
    // "Pago detectado" para que el servidor lo rechace despues. Una imagen que
    // llego por chat lo vuelve el caso comun.
    // Recortado: un QR leido de una imagen puede traer un espacio o un salto al
    // final, y el servidor compara el texto exacto.
    const codigo = raw.trim();
    if (!esCodigoDeKiramoPay(codigo)) {
      setScanError(t('qr_no_es_de_kiramopay'));
      return false;
    }
    setScanError('');
    setScannedQrData(codigo);
    setPaymentAmount('');
    setPayError('');
    setPayResult(null);
    setActiveSheet('scanResult');
  };

  const handleAddScannedContact = () => {
    if (!scannedContact || contactoGuardado || bloqueadoPorHomonimo) return;
    if (esMiPropioNumero(scannedContact.phone)) {
      setEnvioError(t('contact_own_number'));
      return;
    }
    if (buscarContactoPorTelefono(scannedContact.phone)) {
      // Ya estaba guardado (aca o en otra sesion que sincronizo primero):
      // se avisa y se refleja el estado real en vez de duplicar el alta.
      setEnvioError(t('contact_already_exists'));
      setContactoGuardado(true);
      return;
    }
    const contact: SinpeContact = {
      id: Date.now().toString(),
      name: scannedContact.name,
      phone: scannedContact.phone,
      bank: scannedContact.bank || 'Desconocido',
      isFavorite: false,
    };
    dispatch({ type: 'ADD_SINPE_CONTACT', payload: contact });
    setContactoGuardado(true);
  };

  // La llave del envio es la que la pantalla SINPE le da al mismo envio: el
  // telefono y el monto, por persona (ver intentoPendiente). Viaja para el caso
  // de la red que se corta sin traer la respuesta: el envio pudo haber salido,
  // y el reintento tiene que llevar la MISMA llave para que el servidor
  // conteste con aquel envio en vez de hacer otro. Antes se soltaba ante
  // cualquier error —el corte incluido— y se acunaba otra al volver a
  // escanear: reintentar tras un corte mandaba la plata dos veces. Ahora se
  // suelta cuando el envio salio, cuando el servidor contesta que ya estaba
  // hecho, cuando dice que la llave es de otro envio y cuando se cancela el
  // segundo factor, que el servidor pide antes de crear nada.
  const persona = state.user?.id ?? '';

  // Transferencia real por el riel SINPE al usuario escaneado.
  const handleEnviarAEscaneado = async () => {
    if (!scannedContact || enviando || bloqueadoPorHomonimo || sinCuentaDelContacto) return;
    const monto = parseFloat(envioMonto);
    if (!(monto > 0)) return;
    const telefono = normalizarTelefonoCR(scannedContact.phone);
    if (!telefono) {
      setEnvioError(t('sinpe_phone_invalid'));
      return;
    }
    const llave = llaveDelIntento(persona, 'sinpe', `${telefono}|${monto}`, () =>
      typeof crypto !== 'undefined' && 'randomUUID' in crypto
        ? crypto.randomUUID()
        : `scan-${Date.now()}-${Math.random().toString(36).slice(2)}`,
    );
    setEnviando(true);
    setEnvioError('');
    try {
      const res = await getApiLayer().sinpe.send({
        phone: telefono,
        amount: monto,
        description: envioNota,
        idempotencyKey: llave,
      });
      if (!res.success || !res.data) {
        const code = res.error?.code ?? '';
        if (code === MFA_REQUIRED) {
          setLlaveDelMfa(llave);
          setShowEnvioMfa(true);
          return;
        }
        // La llave ya es de otro envio: el siguiente intento necesita otra.
        if (code === 'LLAVE_REUTILIZADA') soltarIntento(persona, 'sinpe', llave);
        // Los mismos textos que la pantalla SINPE: es el mismo envio.
        setEnvioError(
          mensajeDeRechazo(res.error, CLAVES_DEL_RECHAZO_SINPE, CLAVE_GENERICA_DEL_ENVIO, t),
        );
        return;
      }
      // El envio salio, o ya estaba hecho: el siguiente es otro y lleva otra
      // llave. En la repeticion la app no se habia enterado del envio; en los
      // dos casos el saldo, los movimientos y el historial SINPE se traen del
      // servidor.
      soltarIntento(persona, 'sinpe', llave);
      setEnvioYaHecho(res.data.repetida === true);
      setEnvioListo(true);
      refreshAccounts().catch(() => {});
      refreshTransactions().catch(() => {});
      refreshSinpe().catch(() => {});
    } finally {
      setEnviando(false);
    }
  };

  // Antes de ofrecer un boton de pagar, preguntar A QUIEN se le paga. El monto
  // se pinta al instante desde la cadena (parsearQrKiramo se conserva justo
  // para eso); el nombre llega cuando contesta el servidor, y si el servidor no
  // contesta Pagar espera: se ofrece Reintentar.
  //
  // Un rechazo del codigo (no existe, fue retirado) se dice con su motivo.
  // Cualquier otra respuesta es que no se pudo verificar: el servidor responde
  // 500 RESOLVE_FAILED cuando la base no contesta, y sin red llega
  // NETWORK_ERROR. Antes la hoja se quedaba en "—" sin decir nada, y el
  // servidor llegaba a contestar una caida como QR_INVALIDO.
  useEffect(() => {
    if (!scannedQrData) {
      setResuelto(null);
      setResolverFallo(false);
      setCodigoRechazado(false);
      return;
    }
    let cancelado = false;
    (async () => {
      setResolviendo(true);
      setResolverFallo(false);
      setCodigoRechazado(false);
      try {
        const api = getApiLayer();
        if (!api.qrPayments) {
          if (!cancelado) setResolverFallo(true);
          return;
        }
        const res = await api.qrPayments.resolveQr(scannedQrData);
        if (cancelado) return;
        if (res.success && res.data) {
          setResuelto(res.data);
          return;
        }
        const motivo = mensajeDeCobro(t, res.error?.code);
        if (motivo) {
          setPayError(motivo);
          setCodigoRechazado(true);
        } else setResolverFallo(true);
      } catch {
        if (!cancelado) setResolverFallo(true);
      } finally {
        if (!cancelado) setResolviendo(false);
      }
    })();
    return () => { cancelado = true; };
  }, [scannedQrData, t, intentoResolver]);

  // Pago real: paga el QR escaneado por el riel QR del backend (mueve dinero en
  // el ledger). Generar el código no movía dinero; esto sí.
  const handleScannedPayment = async () => {
    if (!scannedQrData || cobroCerrado || codigoRechazado || sinSaberAQuienSePaga) return;
    const amt = parseFloat(paymentAmount);
    const montoAbierto = !resuelto?.chargeId;
    // El nonce se acuna al TOCAR PAGAR, no antes, y solo para el monto abierto:
    // un cobro es de un solo uso y no lo necesita. Sin guiones porque la llave
    // completa tiene que caber en la columna del libro.
    if (montoAbierto && !idemPagoRef.current) {
      idemPagoRef.current =
        typeof crypto !== 'undefined' && 'randomUUID' in crypto
          ? crypto.randomUUID().replace(/-/g, '')
          : `${Date.now().toString(36)}${Math.random().toString(36).slice(2, 12)}`;
    }
    setPayLoading(true);
    setPayError('');
    try {
      const api = getApiLayer();
      if (!api.qrPayments) {
        setPayError(t('qr_pay_error'));
        return;
      }
      const res = await api.qrPayments.scanAndPay({
        qrData: scannedQrData,
        amount: Number.isFinite(amt) && amt > 0 ? amt : undefined,
        // El servidor cobra en la moneda del codigo (qrpayment/service.go) y
        // no deja cambiarla: se manda esa misma para no contradecirlo.
        currency: resuelto?.currency || parsearQrKiramo(scannedQrData)?.moneda || baseAccount?.ccy || 'CRC',
        chargeId: resuelto?.chargeId,
        idempotencyKey: montoAbierto ? idemPagoRef.current : undefined,
      });
      if (res.success && res.data) {
        idemPagoRef.current = '';
        setPayResult(res.data);
        refreshAccounts().catch(() => {});
        return;
      }
      // El nonce se suelta cuando el servidor RECHAZO el pago: el reintento
      // corregido es un pago nuevo. NO se suelta cuando la respuesta nunca
      // llego (red, timeout, 5xx), porque ahi el pago pudo haberse hecho y
      // soltarlo convierte un reintento en un doble cobro.
      const codigo = res.error?.code ?? '';
      // Monto alto: se pide el codigo y el nonce se CONSERVA, porque el
      // reintento tras verificar es este mismo pago (el servidor lo rechazo
      // antes de mover dinero). Si se cierra la hoja sin verificar, se suelta.
      if (codigo === MFA_REQUIRED) {
        setShowPagoMfa(true);
        return;
      }
      if (!PAGO_SIN_CONFIRMAR.has(codigo)) idemPagoRef.current = '';
      // Primero los del cobro, despues los del pago; uno que la pantalla no
      // conoce cae al generico, nunca al texto del servidor.
      setPayError(
        mensajeDeCobro(t, codigo) ||
          mensajeDeRechazo(res.error, CLAVES_DEL_RECHAZO_DEL_PAGO, 'qr_pay_error', t),
      );
    } catch {
      // Excepcion sin respuesta del servidor: el nonce se CONSERVA, y el pago
      // queda sin confirmar como con un corte de red.
      setPayError(t('qr_err_sin_confirmar'));
    } finally {
      setPayLoading(false);
    }
  };

  // El codigo permanente ya esta cuando se abre la hoja: no hay paso previo de
  // "Generar QR". Antes cada toque de ese boton creaba una fila nueva,
  // permanente y pagable para siempre.
  useEffect(() => {
    if (activeSheet !== 'cobrar' || cobrarCode) return;
    let cancelado = false;
    (async () => {
      setCobrarLoading(true);
      setCobrarError('');
      try {
        const api = getApiLayer();
        if (!api.qrPayments) {
          if (!cancelado) setCobrarError(t('qr_gen_error'));
          return;
        }
        const res = await api.qrPayments.getMyCode(baseAccount?.ccy ?? 'CRC');
        if (cancelado) return;
        if (res.success && res.data) setCobrarCode(res.data);
        else setCobrarError(mensajeDelRechazoDelCobro(t, res.error, 'qr_gen_error'));
      } catch {
        if (!cancelado) setCobrarError(t('qr_gen_error'));
      } finally {
        if (!cancelado) setCobrarLoading(false);
      }
    })();
    return () => { cancelado = true; };
  }, [activeSheet, cobrarCode, baseAccount?.ccy, t]);

  // Cobrar un monto NO genera un codigo nuevo: emite un cobro contra el codigo
  // de siempre. Cambiarlo tampoco edita la fila — la reemplaza, y queda el
  // rastro de que se pidio 5.000 y luego 7.500.
  const handleCobrarMonto = async () => {
    const monto = parseFloat(cobrarAmount);
    if (!cobrarCode || !Number.isFinite(monto) || monto <= 0) return;
    setCobrarLoading(true);
    setCobrarError('');
    try {
      const api = getApiLayer();
      if (!api.qrPayments) {
        setCobrarError(t('qr_gen_error'));
        return;
      }
      const res = await api.qrPayments.createCharge({
        qrCodeId: cobrarCode.id,
        amount: monto,
        channel: 'link',
        replaces: cobrarCharge?.id,
      });
      if (res.success && res.data) {
        setCobrarCharge(res.data);
        setCobrarAmount('');
      } else {
        setCobrarError(mensajeDelRechazoDelCobro(t, res.error, 'qr_gen_error'));
        // Si el cobro viejo ya se pago, el estado en pantalla esta atrasado.
        if (res.error?.code === 'COBRO_YA_PAGADO') setCobrarCharge(null);
      }
    } catch {
      setCobrarError(t('qr_gen_error'));
    } finally {
      setCobrarLoading(false);
    }
  };

  // Quitar el monto vuelve al codigo abierto. Sobre un cobro ya pagado NO dice
  // "cancelado": eso es como se llega a pedir el pago dos veces.
  const handleQuitarMonto = async () => {
    if (!cobrarCharge) return;
    setCobrarLoading(true);
    setCobrarError('');
    try {
      const api = getApiLayer();
      if (!api.qrPayments) return;
      const res = await api.qrPayments.cancelCharge(cobrarCharge.id);
      if (res.success || res.error?.code === 'COBRO_CANCELADO') {
        setCobrarCharge(null);
      } else {
        setCobrarError(mensajeDelRechazoDelCobro(t, res.error, 'qr_gen_error'));
        if (res.error?.code === 'COBRO_YA_PAGADO') setCobrarCharge(null);
      }
    } finally {
      setCobrarLoading(false);
    }
  };

  const getCurrencyInfo = (ccy: QRCurrency) => {
    // BTC y ETH no llevan bandera: se dibujan con su logo oficial (LogoCripto).
    const info: Record<QRCurrency, { symbol: string; flag: string; name: string }> = {
      BTC: { symbol: '₿', flag: 'BTC', name: 'Bitcoin' },
      ETH: { symbol: 'Ξ', flag: 'ETH', name: 'Ethereum' },
      CRC: { symbol: '₡', flag: 'CR', name: 'Colones' },
      USD: { symbol: '$', flag: 'US', name: 'Dolares' },
    };
    return info[ccy];
  };

  // Los accesos a las demas funciones, con su icono 3D. El "?" va como hermano
  // de la tarjeta, nunca adentro: la tarjeta ya es un <button> y anidar un boton
  // en otro es HTML invalido. Puesto aqui, se puede preguntar que es una funcion
  // ANTES de entrar a ella.
  //
  // Viajes y pedidos solo aparecen si el servidor tiene un socio real (ver
  // useMercadoDisponible): en produccion, hoy, no.
  type Atajo = { id: string; icono: NombreIcono3D; rotulo: string; titulo: string; texto: string; ayuda: string; onClick?: () => void };
  const atajos = ([
    { id: 'metas', icono: 'metas', rotulo: t('home_savings'), titulo: t('home_savings_view'), texto: t('home_savings_desc'), ayuda: 'savings', onClick: onOpenSavings },
    { id: 'dividir', icono: 'dividir', rotulo: t('home_split'), titulo: t('home_split_view'), texto: t('home_split_desc'), ayuda: 'splitpay', onClick: onOpenSplitPay },
    { id: 'puntos', icono: 'recompensas', rotulo: t('home_loyalty'), titulo: t('home_loyalty_view'), texto: t('home_loyalty_desc'), ayuda: 'loyalty', onClick: onOpenLoyalty },
    { id: 'mercado', icono: 'mercado', rotulo: t('home_marketplace'), titulo: t('home_marketplace_view'), texto: t('home_marketplace_desc'), ayuda: 'marketplace', onClick: onOpenMarketplace },
    { id: 'tarjetas', icono: 'tarjetas', rotulo: t('home_cards'), titulo: t('home_cards_view'), texto: t('home_cards_desc'), ayuda: 'cards', onClick: onOpenCards },
  ] satisfies Atajo[]).filter((a) => a.id !== 'mercado' || mercadoDisponible);

  // Movimientos recientes: el refresco llega solo con la notificacion en vivo
  // (efecto de arriba). En pantalla ancha caben mas.
  const bloqueActividad = (
    <div className="order-3">
      <ActividadReciente
        movimientos={state.transactions.slice(0, cuantosMovimientos)}
        onAbrir={(tx) => { setSelectedTx(tx); setActiveSheet('txDetail'); }}
        onVerTodo={onViewAllTransactions}
        formatearMonto={formatCurrency}
        oculto={saldoOculto}
      />
    </div>
  );

  return (
    // Contenedor: a partir de 44rem de ancho util el Inicio va en dos columnas
    // (saldo, avisos y accesos a la izquierda; actividad y gasto a la derecha).
    // En una sola columna, `contents` deshace los dos grupos y queda el orden
    // de siempre: saldo, avisos, actividad, accesos, cuentas, gasto.
    //
    // El orden del DOM es el que recorren el tabulador y el lector de
    // pantalla, asi que la actividad va en el DOM donde se ve: despues de los
    // avisos fuera de la clase expandida (telefono y tableta, siempre una
    // columna) y en la columna derecha dentro de ella. `order` solo cubre el
    // tramo expandido que todavia no llega a 44rem (menu abierto en ~840 px).
    <div className="@container/inicio px-4 pb-24 pt-4">
      <div className="flex flex-col gap-6 @min-[44rem]/inicio:grid @min-[44rem]/inicio:grid-cols-[minmax(0,1.2fr)_minmax(0,1fr)] @min-[44rem]/inicio:items-start">
        <div className="contents @min-[44rem]/inicio:flex @min-[44rem]/inicio:flex-col @min-[44rem]/inicio:gap-6">
          <div className="order-1">
            <TarjetaDeSaldo
              cuentas={state.accounts}
              monedaBase={monedaDelSaldo}
              cripto={activosCripto}
              onAgregarDinero={() => setActiveSheet('addMoney')}
              acciones={[
                { id: 'enviar', etiqueta: t('send'), onClick: () => onNavigateToSinpe?.('send') },
                { id: 'recibir', etiqueta: t('receive'), onClick: () => onNavigateToSinpe?.('receive') },
                { id: 'escanear', etiqueta: t('accion_escanear'), nombreAccesible: t('scan_qr'), onClick: startQRScan },
                { id: 'cobrar', etiqueta: t('accion_cobrar'), nombreAccesible: t('charge_qr'), onClick: () => setActiveSheet('cobrar') },
              ]}
            />
          </div>

          {/* Banner de novedades: planes, referidos y QR sin comision. Debajo
              del saldo, nunca encima ni tapandolo. Se auto-oculta si no hay
              tarjetas que mostrar; el envoltorio vacio no deja hueco. */}
          <div className="order-2 empty:hidden">
            <BannerInicio onAbrirPlanes={onOpenPlans} onCobrarQR={() => setActiveSheet('cobrar')} />
          </div>

          {!expandida && bloqueActividad}

          <div className="order-4 grid grid-cols-2 gap-3">
            <div className="relative col-span-2">
              <button
                type="button"
                onClick={onOpenAssistant}
                className="kp-toque kp-foco flex w-full items-center gap-3 rounded-[20px] border border-[var(--color-border)] uv-surface-1 p-3.5 pr-12 text-left hover:bg-[var(--color-surface-2)] dark:border-[var(--color-border-dark)] dark:hover:bg-[var(--color-surface-2-dark)]"
              >
                <span className="flex h-12 w-12 shrink-0 items-center justify-center rounded-[15px] bg-[var(--color-surface-3)] dark:bg-[var(--color-surface-3-dark)]">
                  <Icono3D nombre="asistente" tamano={40} />
                </span>
                <span className="min-w-0">
                  <span className="block text-[15px] font-semibold uv-text-primary">{t('assistant_title')}</span>
                  <span className="mt-0.5 block text-xs uv-text-secondary">{t('assistant_card_desc')}</span>
                </span>
              </button>
              <HelpButton topic="assistant" className="absolute top-2 right-2" />
            </div>

            {atajos.map((a, i) => (
              // Con un numero impar de accesos, el ultimo ocupa la fila entera
              // en vez de dejar un hueco al lado.
              <div key={a.id} className={`relative ${i === atajos.length - 1 && atajos.length % 2 === 1 ? 'col-span-2' : ''}`}>
                <button
                  type="button"
                  onClick={a.onClick}
                  className="kp-toque kp-foco flex h-full w-full flex-col items-start rounded-[20px] border border-[var(--color-border)] uv-surface-1 p-3.5 text-left hover:bg-[var(--color-surface-2)] dark:border-[var(--color-border-dark)] dark:hover:bg-[var(--color-surface-2-dark)]"
                >
                  <span className="flex items-center gap-2 pr-8">
                    <span className="flex h-10 w-10 shrink-0 items-center justify-center rounded-[13px] bg-[var(--color-surface-3)] dark:bg-[var(--color-surface-3-dark)]">
                      <Icono3D nombre={a.icono} tamano={34} />
                    </span>
                    <span className="text-xs font-medium uv-text-muted">{a.rotulo}</span>
                  </span>
                  <span className="mt-2.5 block text-[15px] font-semibold uv-text-primary">{a.titulo}</span>
                  <span className="mt-0.5 block text-xs uv-text-secondary">{a.texto}</span>
                </button>
                <HelpButton topic={a.ayuda} className="absolute top-2 right-2" />
              </div>
            ))}
          </div>

          {/* Cuentas (de lado). La elegida es la moneda base: la del total y la
              que paga un QR. */}
          <div className="order-5">
            <h2 className="mb-3 text-[17px] font-semibold tracking-[-0.01em] uv-text-primary">{t('accounts')}</h2>
            <div
              className="flex gap-3 overflow-x-auto no-scrollbar"
              style={{
                paddingTop: HOLGURA_SOMBRA_CARRUSEL.arriba,
                paddingRight: HOLGURA_SOMBRA_CARRUSEL.lado,
                paddingBottom: HOLGURA_SOMBRA_CARRUSEL.abajo,
                paddingLeft: HOLGURA_SOMBRA_CARRUSEL.lado,
                marginTop: -HOLGURA_SOMBRA_CARRUSEL.arriba,
                marginRight: -HOLGURA_SOMBRA_CARRUSEL.lado,
                marginBottom: RELLENO_BAJO_EL_CARRUSEL - HOLGURA_SOMBRA_CARRUSEL.abajo,
                marginLeft: -HOLGURA_SOMBRA_CARRUSEL.lado,
              }}
              role="tablist"
              aria-label={t('accounts')}
            >
              {state.accounts.map((acc) => {
                const selected = state.baseCurrency === acc.ccy;
                return (
                  <button
                    key={acc.ccy}
                    role="tab"
                    aria-selected={selected}
                    onClick={() => dispatch({ type: 'SET_BASE_CURRENCY', payload: acc.ccy })}
                    className={`kp-toque kp-foco min-w-[160px] p-4 rounded-[20px] border cursor-pointer flex flex-col justify-between h-32 text-left uv-surface-1 uv-text-primary ${
                      selected
                        ? 'border-transparent ring-2 ring-inset ring-[var(--color-primary)] uv-shadow-primary'
                        : 'border-[var(--color-border)] dark:border-[var(--color-border-dark)] uv-shadow-soft hover:uv-shadow-elevated'
                    }`}
                  >
                    <div className="flex justify-between items-center">
                      <Bandera pais={acc.flag} className="text-2xl" />
                      <span className="text-[11px] font-semibold uv-text-muted">{acc.ccy}</span>
                    </div>
                    <div>
                      <div className="text-lg font-semibold truncate kp-num">
                        {saldoOculto ? (
                          <>
                            <span aria-hidden="true">••••</span>
                            <span className="sr-only">{t('saldo_oculto')}</span>
                          </>
                        ) : (
                          formatCurrency(acc.balance, acc.ccy)
                        )}
                      </div>
                      <div className="text-xs truncate uv-text-muted">{nombreDeCuenta(acc, t)}</div>
                    </div>
                  </button>
                );
              })}

              {/* Add Account Button */}
              <button
                onClick={() => setActiveSheet('addAccount')}
                className="kp-toque kp-foco min-w-[100px] h-32 flex flex-col items-center justify-center rounded-[20px] border-2 border-dashed border-[var(--color-border-strong)] dark:border-[var(--color-border-strong-dark)] uv-text-muted hover:bg-[var(--color-surface-muted)] dark:hover:bg-[var(--color-surface-muted-dark)] transition-colors"
              >
                <div className="w-10 h-10 rounded-full bg-[var(--color-surface-muted)] dark:bg-[var(--color-surface-muted-dark)] flex items-center justify-center mb-2">
                  <Icons.Plus size={20} />
                </div>
                <span className="text-xs font-semibold">{t('add_new')}</span>
              </button>
            </div>
          </div>
        </div>

        <div className="contents @min-[44rem]/inicio:flex @min-[44rem]/inicio:flex-col @min-[44rem]/inicio:gap-6">
          {expandida && bloqueActividad}

          {/* Gastado este mes: al final a pedido del dueno, el resumen del
              gasto es consulta ocasional, no lo primero del dia. Las cifras son
              las de Analisis (useGastoDelMes): el mismo resumen del servidor. */}
          <button
            onClick={onOpenAnalytics}
            aria-busy={gastoMes.estado === 'cargando'}
            className="order-6 kp-toque kp-foco w-full text-left uv-surface-1 rounded-[20px] border border-[var(--color-border)] dark:border-[var(--color-border-dark)] p-4 hover:bg-[var(--color-surface-2)] dark:hover:bg-[var(--color-surface-2-dark)]"
          >
            {/* Envuelve en vez de recortar: en idiomas largos la comparacion baja
                de linea y el monto se sigue leyendo completo. */}
            <div className="flex flex-wrap items-start justify-between gap-x-2 gap-y-1.5">
              <div className="flex items-start gap-3">
                <span className="flex h-10 w-10 shrink-0 items-center justify-center rounded-[13px] bg-[var(--color-surface-3)] dark:bg-[var(--color-surface-3-dark)]">
                  <Icono3D nombre="analisis" tamano={34} />
                </span>
                <div>
                  <p className="text-[13px] font-medium uv-text-secondary">{t('home_spent_month')}</p>
                  {gastoMes.estado === 'cargando' ? (
                    // Mientras llega el resumen no hay cifra: un cero aqui se leeria
                    // como "no gastaste nada".
                    <div className="h-8 w-36 mt-0.5 rounded-lg bg-[var(--color-surface-muted)] dark:bg-[var(--color-surface-muted-dark)] animate-pulse" aria-hidden="true" />
                  ) : gastoMes.estado === 'sin_datos' ? (
                    <p className="mt-1 flex items-start gap-1.5 text-sm uv-text-secondary">
                      <Icons.AlertTriangle size={16} className="shrink-0 mt-0.5" aria-hidden="true" />
                      {t('home_spent_failed')}
                    </p>
                  ) : (
                    <p className="text-2xl font-semibold tracking-[-0.02em] uv-text-primary kp-num mt-0.5">
                      {saldoOculto ? (
                        // El ojo de la tarjeta de saldo tapa todas las cifras
                        // del Inicio, no solo el saldo.
                        <>
                          <span aria-hidden="true">••••••</span>
                          <span className="sr-only">{t('monto_oculto')}</span>
                        </>
                      ) : (
                        formatCurrency(gastoMes.gastado, gastoMes.moneda)
                      )}
                    </p>
                  )}
                </div>
              </div>
              {gastoMes.variacion !== null && Math.abs(gastoMes.variacion) >= 1 && (() => {
                const Icono = gastoMes.variacion <= 0 ? Icons.TrendingDown : Icons.TrendingUp;
                return (
                  <span className={`shrink-0 inline-flex items-center gap-1 text-[11px] font-bold px-2 py-1 rounded-full tabular-nums ${gastoMes.variacion <= 0 ? 'uv-chip-success' : 'uv-chip-danger'}`}>
                    <Icono size={12} aria-hidden="true" />
                    {Math.abs(gastoMes.variacion).toFixed(0)}% {t('home_vs_last_month')}
                  </span>
                );
              })()}
            </div>
            {/* La curva no lleva cifras, pero al tocarla las muestra: con el
                saldo oculto no se dibuja. */}
            {!saldoOculto && gastoMes.acumulado.length >= 2 && gastoMes.gastado > 0 && (
              <GraficoArea
                puntos={gastoMes.acumulado}
                etiquetas={gastoMes.dias.map((d) => `${Number(d.slice(8, 10))}/${Number(d.slice(5, 7))}`)}
                alto={72}
                className="mt-2 -mx-1"
                formato={(v) => formatCurrency(v, gastoMes.moneda)}
                titulo={t('home_spent_month')}
              />
            )}
            {gastoMes.estado === 'respaldo' && (
              <p className="mt-2 flex items-start gap-1.5 text-[11px] uv-text-muted">
                <Icons.Info size={13} className="shrink-0 mt-px" aria-hidden="true" />
                {t('analytics_offline')}
              </p>
            )}
            {gastoMes.otrasMonedas > 0 && (
              <p className="mt-2 text-[11px] uv-text-muted">
                {t('other_currency_note').replace('{n}', String(gastoMes.otrasMonedas))}
              </p>
            )}
          </button>
        </div>
      </div>

      {/* --- Bottom Sheets --- */}

      {/* Cobrar con QR. El codigo permanente esta SIEMPRE: cobrar un monto no
          genera otro, emite un cobro con su propio QR y el rotulo se queda
          intacto debajo. */}
      <BottomSheet
        isOpen={activeSheet === 'cobrar'}
        onClose={() => { setActiveSheet('none'); setCobrarAmount(''); setCobrarError(''); }}
        title={t('charge_qr')}
      >
        <div className="p-2 space-y-5">
          <ErrorALaVista mensaje={cobrarError} className="text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-sm text-center" />

          {!cobrarCode ? (
            <div className="flex items-center justify-center py-16">
              <div className="w-8 h-8 border-2 border-[var(--color-primary)] border-t-transparent rounded-full animate-spin" />
            </div>
          ) : (
            <div className="flex flex-col items-center space-y-4">
              {/* El codigo mide en unidades de espaciado: en una pantalla baja se encoge con la hoja (index.css, .kp-hoja) junto con su margen blanco. */}
              <div ref={qrCobrarRef} className="bg-white p-4 rounded-2xl border border-gray-200 shadow-sm [&>svg]:h-auto [&>svg]:w-50">
                <QRCodeSVG value={(cobrarCharge ?? cobrarCode).qrData} size={200} />
              </div>

              {cobrarCharge ? (
                <div className="text-center">
                  <p className="text-3xl font-black uv-text-primary tabular-nums">
                    {formatCurrency(cobrarCharge.amount, cobrarCharge.currency as QRCurrency)}
                  </p>
                  <p className="text-xs uv-text-muted mt-1">
                    {t('qr_vence_en').replace('{tiempo}', textoDeDuracion(minutosParaVencer(cobrarCharge.expiresAt), t))}
                  </p>
                </div>
              ) : (
                <p className="text-sm text-gray-500 text-center max-w-[280px]">{t('qr_personal_ayuda')}</p>
              )}

              {/* El campo de monto es una accion OPCIONAL sobre el codigo que ya
                  esta en pantalla, no un paso previo para tenerlo. */}
              <div className="w-full">
                <label className="text-xs text-gray-500 font-medium mb-1 block">
                  {t('charge_amount_optional')}
                </label>
                <div className="flex items-center bg-[var(--color-surface-muted)] dark:bg-[var(--color-surface-muted-dark)] rounded-xl px-4 py-3">
                  <span className="text-xl font-bold text-gray-400 mr-2">{baseAccount?.symbol ?? '₡'}</span>
                  <CampoMonto
                    value={cobrarAmount}
                    onChange={setCobrarAmount}
                    placeholder="0.00"
                    className="flex-1 min-w-0 bg-transparent text-xl font-bold outline-none uv-text-primary"
                  />
                </div>
              </div>

              <div className="flex gap-3 w-full">
                <button
                  onClick={() => { navigator.clipboard?.writeText((cobrarCharge ?? cobrarCode).qrData); }}
                  className="shrink-0 border border-[var(--color-border)] dark:border-[var(--color-border-dark)] uv-text-primary py-3 px-5 rounded-xl font-bold flex items-center justify-center gap-2"
                >
                  <Icons.Copy size={18} /> {t('copy')}
                </button>
                <button
                  onClick={handleCobrarMonto}
                  disabled={cobrarLoading || !(parseFloat(cobrarAmount) > 0)}
                  className="flex-1 min-w-0 bg-[var(--color-primary-fill)] hover:bg-[var(--color-primary-hover)] text-white py-3 px-3 rounded-xl font-bold leading-tight disabled:opacity-50"
                >
                  {cobrarLoading ? t('loading') : cobrarCharge ? t('qr_cambiar_monto') : t('qr_cobrar_monto')}
                </button>
              </div>

              {/* La imagen lleva el QR que se ve: el codigo fijo con el nombre, o
                  el cobro con su monto. */}
              <BotonCompartirQr
                key={(cobrarCharge ?? cobrarCode).qrData}
                contenedor={qrCobrarRef}
                titulo={cobrarCharge ? formatCurrency(cobrarCharge.amount, cobrarCharge.currency as QRCurrency) : nombreDeQuienCobra}
                subtitulo={cobrarCharge ? nombreDeQuienCobra : undefined}
                pie={t('qr_card_pie')}
                nombreArchivo={cobrarCharge ? 'kiramopay-cobro.png' : 'kiramopay-qr.png'}
              />

              {cobrarCharge && (
                <button
                  onClick={handleQuitarMonto}
                  disabled={cobrarLoading}
                  className="w-full py-3 rounded-xl border border-[var(--color-border)] dark:border-[var(--color-border-dark)] uv-text-secondary font-bold disabled:opacity-50"
                >
                  {t('qr_quitar_monto')}
                </button>
              )}
            </div>
          )}
        </div>
      </BottomSheet>

      {/* Agregar dinero. Sobre el saldo en colones abria "Depositar Crypto /
          proximamente": otra cosa que lo que se pidio. Dice como entra dinero
          hoy —recibir de otra cuenta KiramoPay, por numero o por QR—, lleva a
          las dos pantallas donde se hace, y avisa que cargar desde el banco
          llega con la conexion a SINPE. */}
      <BottomSheet isOpen={activeSheet === 'addMoney'} onClose={() => setActiveSheet('none')} title={t('add_money')}>
        <div className="space-y-5 px-1 pb-2">
          <div className="flex items-start gap-3">
            <div className="flex h-12 w-12 shrink-0 items-center justify-center rounded-2xl bg-[var(--color-success-soft)] text-[var(--color-success)]">
              <Icons.Receive size={22} aria-hidden="true" />
            </div>
            <div className="min-w-0">
              <h3 className="text-base font-bold uv-text-primary">{t('add_money_today_title')}</h3>
              <p className="mt-1 text-sm uv-text-secondary leading-relaxed">{t('add_money_today_desc')}</p>
            </div>
          </div>

          <div className="grid grid-cols-2 gap-3">
            <Button
              variant="primary"
              size="lg"
              fullWidth
              leftIcon={<Icons.Receive size={18} aria-hidden="true" />}
              onClick={() => { setActiveSheet('none'); onNavigateToSinpe?.('receive'); }}
            >
              {t('receive')}
            </Button>
            <Button
              variant="secondary"
              size="lg"
              fullWidth
              leftIcon={<Icons.QrCode size={18} aria-hidden="true" />}
              onClick={() => setActiveSheet('cobrar')}
            >
              {t('my_qr_short')}
            </Button>
          </div>

          <p
            role="note"
            className="flex items-start gap-2 rounded-xl uv-surface-2 p-3 text-sm uv-text-secondary leading-relaxed"
          >
            <Icons.Info size={16} className="mt-0.5 shrink-0" aria-hidden="true" />
            {t('add_money_bank_soon')}
          </p>
        </div>
      </BottomSheet>

      {/* Agregar cuenta. Antes ofrecia libras, yenes, bitcoin y ether, y al
          elegir una creaba una cuenta SOLO en el telefono (sin servidor) que la
          siguiente sincronizacion borraba sin aviso. El servidor maneja
          colones y dolares, y la hoja lo dice en vez de fingir. */}
      <BottomSheet isOpen={activeSheet === 'addAccount'} onClose={() => setActiveSheet('none')} title={t('open_new_account')}>
        <div className="flex flex-col items-center text-center py-6 px-2 gap-3">
          <div className="w-16 h-16 rounded-2xl bg-[var(--color-surface-muted)] dark:bg-[var(--color-surface-muted-dark)] flex items-center justify-center">
            <Icons.Wallet size={30} className="text-[var(--color-primary)] dark:text-[var(--color-primary-light)]" aria-hidden="true" />
          </div>
          <h3 className="text-lg font-bold uv-text-primary text-balance">{t('accounts_other_ccy_title')}</h3>
          <p className="text-sm uv-text-secondary max-w-[320px] leading-relaxed">{t('accounts_other_ccy_desc')}</p>
          {onOpenCrypto && (
            <div className="w-full max-w-[340px] mt-3 pt-4 border-t border-[var(--color-border)] dark:border-[var(--color-border-dark)] space-y-3">
              <p className="text-sm uv-text-secondary leading-relaxed">
                {rellenar(t('accounts_crypto_hint'), { seccion: t('nav_crypto') })}
              </p>
              <Button
                variant="secondary"
                size="lg"
                fullWidth
                leftIcon={<Icons.Bitcoin size={18} aria-hidden="true" />}
                onClick={() => { setActiveSheet('none'); onOpenCrypto(); }}
              >
                {rellenar(t('accounts_go_crypto'), { seccion: t('nav_crypto') })}
              </Button>
            </div>
          )}
        </div>
      </BottomSheet>

      {/* Detalle del movimiento: compartido con "Todos los movimientos". */}
      <TransactionDetailSheet tx={selectedTx} isOpen={activeSheet === 'txDetail'} onClose={() => setActiveSheet('none')} />

      {/* QR Scanner Sheet — cámara real (jsQR) con fallback manual */}
      <BottomSheet
        isOpen={activeSheet === 'scanner'}
        onClose={() => setActiveSheet('none')}
        title={t('qr_scanner')}
      >
        <QrScannerPanel active={activeSheet === 'scanner'} onDecode={handleScannedCode} error={scanError}>
          {/* Monedas soportadas */}
          <div className="flex gap-4 justify-center mt-6">
            {(['BTC', 'ETH', 'CRC', 'USD'] as QRCurrency[]).map((ccy) => {
              const info = getCurrencyInfo(ccy);
              return (
                <div key={ccy} className="flex flex-col items-center">
                  {tieneLogoCripto(ccy) ? (
                    <LogoCripto simbolo={ccy} size={40} className="mb-1" />
                  ) : (
                    <div className="w-10 h-10 rounded-full bg-[var(--color-surface-muted)] dark:bg-[var(--color-surface-muted-dark)] flex items-center justify-center text-lg mb-1">
                      <Bandera pais={info.flag} />
                    </div>
                  )}
                  <span className="text-xs text-gray-500">{ccy}</span>
                </div>
              );
            })}
          </div>
        </QrScannerPanel>
      </BottomSheet>

      {/* Scan Result / Pay Sheet — pago real via scanAndPay (mueve dinero en el ledger).
          Revisar antes de pagar tiene la forma de la revision de SINPE (fase 3):
          a quien, cuanto en grande, que va a pasar, y un boton que dice cuanto. */}
      {scannedQrData && (
        <BottomSheet
          isOpen={activeSheet === 'scanResult'}
          onClose={() => { setActiveSheet('none'); setScannedQrData(null); setPaymentAmount(''); setPayError(''); setPayResult(null); }}
          title={payResult ? t('payment_done') : t('qr_revisar_titulo')}
          dismissable={!payLoading}
        >
          {payResult ? (
            <div className="flex flex-col items-center pt-1 text-center">
              <Ilustracion3D nombre="pagoListo" tamano={136} prioritaria className="kp-aparece" />
              {/* El monto con el formato de la app, como el resto de las
                  pantallas. El titulo de la hoja ya dice "Pago realizado": bajo
                  el monto va a quien se le pago, no la misma frase otra vez. */}
              <CifraGrande valor={payResult.amount} moneda={payResult.currency} className="mt-4" />
              {(resuelto?.merchantName || resuelto?.payeeName) && (
                <p className="mt-3 text-[15px] uv-text-secondary">{resuelto?.merchantName || resuelto?.payeeName}</p>
              )}
              <div className="mt-6 w-full">
                <BotonDeRevision
                  onClick={() => { setActiveSheet('none'); setScannedQrData(null); setPaymentAmount(''); setPayResult(null); }}
                  etiqueta={t('done')}
                  etiquetaProcesando={t('done')}
                />
              </div>
            </div>
          ) : (() => {
            // El QR de KiramoPay trae el monto adentro (en centimos): si es
            // fijo, se MUESTRA grande y pagar es UN toque — nada de payload
            // tecnico en pantalla ni de teclear lo que el codigo ya dice.
            // El monto sale de la cadena al instante, para que no haya
            // pantalla en blanco entre escanear y ver cuanto se debe; el
            // nombre de quien cobra llega cuando contesta /qr/resolve.
            const qr = parsearQrKiramo(scannedQrData || '');
            const montoFijo = resuelto?.amount
              ? resuelto.amount
              : (qr && qr.monto > 0 ? qr.monto : null);
            const cobrador = resuelto?.merchantName || resuelto?.payeeName || '';
            // La moneda en la que se paga es la del codigo, tambien en los de
            // monto abierto: el servidor no deja cambiarla
            // (qrpayment/service.go). La cuenta base queda de respaldo para un
            // codigo que todavia no se resolvio ni se pudo leer.
            const monedaDelPago = resuelto?.currency || qr?.moneda || baseAccount?.ccy || 'CRC';
            const tecleado = parseFloat(paymentAmount);
            const montoAPagar = montoFijo ?? (Number.isFinite(tecleado) && tecleado > 0 ? tecleado : null);
            const cuentaDelPago = state.accounts.find((a) => a.ccy === monedaDelPago);
            const dinero = (v: number) => formatMoney(v, monedaDelPago as CurrencyCode, { decimals: 2 });
            // Con el saldo a la vista en rojo, el boton no ofrece un pago que
            // el servidor va a rechazar.
            const sinFondos = !!cuentaDelPago && montoAPagar !== null && cuentaDelPago.balance < montoAPagar;
            const filas: FilaDeRevision[] = [
              // La comision del QR la paga el comercio (feeFromReceiver en
              // backend/internal/qrpayment/service.go): quien paga no paga mas.
              { clave: 'comision', etiqueta: t('envio_comision'), valor: dinero(0), nota: t('qr_sin_costo_para_ti'), tono: 'exito' },
              ...(cuentaDelPago && montoAPagar !== null
                ? [
                    cuentaDelPago.balance >= montoAPagar
                      ? { clave: 'saldo', etiqueta: t('envio_tu_saldo'), valor: `${dinero(cuentaDelPago.balance)} → ${dinero(cuentaDelPago.balance - montoAPagar)}` }
                      : { clave: 'saldo', etiqueta: t('envio_tu_saldo'), valor: dinero(cuentaDelPago.balance), nota: t('insufficient_funds'), tono: 'peligro' as const },
                  ]
                : []),
              { clave: 'llega', etiqueta: t('envio_llega'), valor: t('envio_al_instante') },
            ];
            const cerrarHoja = () => { setActiveSheet('none'); setScannedQrData(null); setPaymentAmount(''); setPayError(''); };
            return (
              <div className="flex flex-col gap-4">
                {/* A quien se le paga va PRIMERO. Un codigo pegado en un
                    mostrador se puede tapar con el de otro, y hasta ahora la
                    hoja de pago no mostraba nunca quien recibe. */}
                {!codigoRechazado && (
                <div className="flex flex-col items-center pt-1 text-center">
                  <CaraDeRevision>
                    {cobrador ? <span aria-hidden="true">{iniciales(cobrador)}</span> : <IconosLinea.Escanear size={28} />}
                  </CaraDeRevision>
                  <p className="mt-3 text-[13px] uv-text-muted">{t('qr_le_pagas_a')}</p>
                  {cobrador ? (
                    <>
                      <p className="mt-0.5 max-w-full break-words text-[17px] font-semibold uv-text-primary">{cobrador}</p>
                      {resuelto?.locationName && (
                        <p className="mt-0.5 text-[13px] uv-text-secondary">{resuelto.locationName}</p>
                      )}
                    </>
                  ) : resolviendo ? (
                    <p className="mt-0.5 text-sm uv-text-secondary">{t('qr_verificando')}</p>
                  ) : resolverFallo ? (
                    <div className="mt-1 flex flex-col items-center gap-1.5" aria-live="polite">
                      <p id="pago-sin-verificar" className="text-sm text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)]">{t('qr_err_no_se_pudo_verificar')}</p>
                      <button
                        type="button"
                        onClick={() => setIntentoResolver((n) => n + 1)}
                        className="kp-toque inline-flex min-h-11 items-center gap-1.5 px-3 text-sm font-semibold text-[var(--color-primary)] dark:text-[var(--color-primary-light)] hover:underline uv-focus-ring rounded-md"
                      >
                        <Icons.RefreshCw size={14} aria-hidden="true" />
                        {t('error_retry')}
                      </button>
                    </div>
                  ) : (
                    <p className="mt-0.5 text-sm uv-text-muted">—</p>
                  )}

                  {/* Un codigo rechazado no se paga: ni monto que teclear ni boton. */}
                  {montoFijo !== null ? (
                    <>
                      <p className="mt-5 text-[13px] uv-text-muted">{t('qr_te_solicitan')}</p>
                      <CifraGrande valor={montoFijo} moneda={monedaDelPago} tachada={!!cobroCerrado} className="mt-2" />
                    </>
                  ) : (
                    <div className="mt-5 w-full text-left">
                      <label htmlFor="qr-monto-abierto" className="mb-2 block text-[13px] font-medium uv-text-secondary">
                        {t('amount')} ({monedaDelPago})
                      </label>
                      <div className="flex items-center rounded-[18px] border border-[var(--color-border)] bg-[var(--color-surface-2)] px-4 py-3 focus-within:border-[var(--color-primary)] dark:border-[var(--color-border-dark)] dark:bg-[var(--color-surface-2-dark)]">
                        <span aria-hidden="true" className="mr-2 text-2xl font-semibold uv-text-secondary">{partesDelMonto(0, monedaDelPago).simbolo || monedaDelPago}</span>
                        {/* min-w-0: sin el, el ancho propio del input (unos 20
                            caracteres) desbordaba la caja a 390 px y la hoja
                            se corria de lado al enfocarlo. */}
                        <CampoMonto
                          id="qr-monto-abierto"
                          value={paymentAmount}
                          onChange={setPaymentAmount}
                          placeholder="0.00"
                          className="kp-num flex-1 min-w-0 bg-transparent text-3xl font-semibold outline-none uv-text-primary"
                          autoFocus
                        />
                      </div>
                    </div>
                  )}
                </div>
                )}

                {!codigoRechazado && !cobroCerrado && <FilasDeRevision filas={filas} />}

                {cobroCerrado ? (
                  // El cobro ya no se puede pagar: se dice de entrada y no se
                  // ofrece un boton que solo puede fallar.
                  <div role="status" className="flex gap-3 rounded-2xl bg-[var(--color-warning-soft)] p-4 text-left">
                    <Icons.AlertCircle size={20} className="mt-0.5 shrink-0 text-[var(--color-warning-strong)] dark:text-[var(--color-warning-strong-dark)]" aria-hidden="true" />
                    <div className="min-w-0">
                      <p className="text-sm font-bold uv-text-primary">{mensajeDeCobro(t, cobroCerrado)}</p>
                      {cobroCerrado !== 'COBRO_REEMPLAZADO' && (
                        <p className="mt-1 text-xs leading-relaxed uv-text-secondary">{t('qr_cobro_cerrado_hint')}</p>
                      )}
                    </div>
                  </div>
                ) : payError ? (
                  <ErrorALaVista mensaje={payError} className="text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-sm text-center" />
                ) : null}

                {cobroCerrado || codigoRechazado ? (
                  <BotonSecundarioDeRevision onClick={cerrarHoja}>{t('close')}</BotonSecundarioDeRevision>
                ) : (
                  <div className="flex flex-col gap-1">
                    <BotonDeRevision
                      onClick={handleScannedPayment}
                      bloqueado={sinSaberAQuienSePaga || montoAPagar === null || sinFondos}
                      procesando={payLoading}
                      describedBy={resolverFallo ? 'pago-sin-verificar' : undefined}
                      etiqueta={montoAPagar !== null ? rellenar(t('qr_pagar_monto'), { monto: dinero(montoAPagar) }) : t('pay')}
                      etiquetaProcesando={t('paying')}
                    />
                    <BotonSecundarioDeRevision onClick={cerrarHoja} disabled={payLoading}>{t('cancel')}</BotonSecundarioDeRevision>
                  </div>
                )}
              </div>
            );
          })()}
        </BottomSheet>
      )}

      {/* Envio directo al usuario escaneado: escanear -> monto -> enviar.
          Guardar el contacto es la accion secundaria, no el destino. */}
      <BottomSheet
        isOpen={activeSheet === 'enviarA'}
        onClose={() => { setActiveSheet('none'); setScannedContact(null); }}
        dismissable={!enviando}
        title={envioListo && !envioYaHecho ? t('payment_done') : t('send_money')}
      >
        {scannedContact && (
          <div className="space-y-5">
            <div className="flex items-center gap-3">
              <div className="w-12 h-12 uv-gradient-brand rounded-full flex items-center justify-center text-white text-xl font-bold shrink-0">
                {(evaluacionContacto?.nombre ?? scannedContact.name).charAt(0)}
              </div>
              <div className="min-w-0">
                <p className="text-base font-bold uv-text-primary truncate">{evaluacionContacto?.nombre ?? scannedContact.name}</p>
                <p className="text-sm uv-text-muted tabular-nums">{formatearTelefonoCR(scannedContact.phone)}</p>
                {/* El nombre de un QR lo escribe quien lo creo: o es el que la
                    persona ya guardo bajo ese numero, o se dice que no esta
                    verificado. */}
                <LineaDelDestinatario
                  estado={destinatario}
                  porDefecto={evaluacionContacto?.nombreSinVerificar ? t('contact_name_unverified') : t('contact_saved_in_contacts')}
                />
              </div>
            </div>

            {envioListo ? (
              <div className="flex flex-col items-center py-4 gap-3">
                {/* La repeticion no se celebra: sin la ilustracion de envio listo. */}
                {envioYaHecho ? (
                  <div className="w-14 h-14 rounded-full bg-[var(--color-success-soft)] text-[var(--color-success)] flex items-center justify-center">
                    <Icons.CheckCircle size={28} />
                  </div>
                ) : (
                  <Ilustracion3D nombre="envioListo" tamano={136} prioritaria className="kp-aparece" />
                )}
                {/* La repeticion lo dice en el cuerpo y no en el titulo de la
                    hoja, que va en una sola linea y se recortaria. */}
                {envioYaHecho && (
                  <p className="text-lg font-bold uv-text-primary text-center text-balance">{t('sinpe_ya_hecho')}</p>
                )}
                <p className="text-2xl font-black uv-text-primary tabular-nums">{formatCurrency(parseFloat(envioMonto), 'CRC')}</p>
                {envioYaHecho && (
                  <p className="text-sm uv-text-muted text-center">{t('sinpe_ya_hecho_desc')}</p>
                )}
                <button
                  onClick={() => { setActiveSheet('none'); setScannedContact(null); }}
                  className="mt-2 w-full py-3.5 rounded-xl bg-[var(--color-primary-fill)] hover:bg-[var(--color-primary-hover)] text-white font-bold"
                >
                  {t('done')}
                </button>
              </div>
            ) : (
              <>
                {/* Mismo nombre que un contacto guardado, OTRO numero: el trueque
                    que hace un QR de chat para hacerse pasar por alguien conocido.
                    No se envia hasta que la persona confirme el numero. */}
                {evaluacionContacto?.homonimo && (
                  <div role="alert" className="flex gap-3 rounded-2xl bg-[var(--color-warning-soft)] p-4 text-left">
                    <Icons.AlertCircle size={20} className="mt-0.5 shrink-0 text-[var(--color-warning-strong)] dark:text-[var(--color-warning-strong-dark)]" aria-hidden="true" />
                    <div className="min-w-0">
                      <p className="text-sm font-bold uv-text-primary">
                        {avisoDeHomonimo(t('contact_homonym_warning'), evaluacionContacto.homonimo)}
                      </p>
                      {!homonimoConfirmado && (
                        <button
                          type="button"
                          onClick={() => setHomonimoConfirmado(true)}
                          className="mt-2 text-sm font-bold text-[var(--color-primary)] dark:text-[var(--color-primary-light)] hover:underline uv-focus-ring rounded-md"
                        >
                          {t('contact_homonym_confirm')}
                        </button>
                      )}
                    </div>
                  </div>
                )}

                {/* El QR dice un nombre y el numero esta registrado a otro, o el
                    numero no tiene cuenta de KiramoPay. */}
                {nombreNoCoincide && (
                  <AvisoDelDestinatario
                    tipo="no_coincide"
                    confirmado={nombreConfirmado}
                    onConfirmar={() => setNombreConfirmado(true)}
                  />
                )}
                {sinCuentaDelContacto && <AvisoDelDestinatario tipo="sin_cuenta" />}

                {/* Monto: el unico campo obligatorio, grande y con foco */}
                <div className="text-center py-2">
                  <div className="flex items-center justify-center gap-1">
                    <span className="text-3xl font-bold uv-text-muted">₡</span>
                    <CampoMonto
                      autoFocus
                      value={envioMonto}
                      onChange={(v) => { setEnvioMonto(v); setEnvioError(''); }}
                      placeholder="0"
                      autoWidth
                      className="text-4xl font-black uv-text-primary bg-transparent outline-none max-w-full text-center tabular-nums placeholder:uv-text-muted"
                    />
                  </div>
                </div>

                <input
                  type="text"
                  value={envioNota}
                  onChange={(e) => setEnvioNota(e.target.value)}
                  placeholder={t('sinpe_send_desc_ph')}
                  maxLength={60}
                  className="w-full h-12 px-4 rounded-xl uv-surface-2 uv-text-primary text-sm outline-none border border-transparent focus:border-[var(--color-primary)]"
                />

                {envioError && (
                  <p className="text-[var(--color-danger)] dark:text-[var(--color-danger-strong-dark)] text-sm flex items-start gap-1.5">
                    {/* Con un texto de varias lineas, items-center dejaba el
                        icono a media altura y el flex lo encogia a un punto. */}
                    <Icons.AlertCircle size={14} className="shrink-0 mt-0.5" /> {envioError}
                  </p>
                )}

                <button
                  onClick={handleEnviarAEscaneado}
                  disabled={enviando || bloqueadoPorHomonimo || sinCuentaDelContacto || !(parseFloat(envioMonto) > 0)}
                  className="w-full py-4 rounded-xl bg-[var(--color-primary-fill)] hover:bg-[var(--color-primary-hover)] text-white font-bold flex items-center justify-center gap-2 disabled:opacity-50"
                >
                  {enviando ? (
                    <>
                      <div className="w-4 h-4 rounded-full border-2 border-white/40 border-t-white animate-spin" />
                      {t('processing')}
                    </>
                  ) : (
                    <>
                      <Icons.Send size={18} /> {t('send_money')}
                    </>
                  )}
                </button>

                <button
                  onClick={handleAddScannedContact}
                  disabled={contactoGuardado || bloqueadoPorHomonimo || (!!scannedContact && !!buscarContactoPorTelefono(scannedContact.phone))}
                  className="w-full py-2.5 text-sm font-semibold text-[var(--color-primary)] dark:text-[var(--color-primary-light)] disabled:opacity-50"
                >
                  {contactoGuardado || (scannedContact && buscarContactoPorTelefono(scannedContact.phone))
                    ? t('sinpe_contact_saved')
                    : t('add_contact')}
                </button>
              </>
            )}
          </div>
        )}
      </BottomSheet>

      {/* TOTP para pagar por QR un monto alto. Cerrar sin verificar suelta el
          nonce (el servidor no movio nada) y deja dicho por que no se pago. */}
      <MfaChallengeSheet
        isOpen={showPagoMfa}
        onClose={() => {
          setShowPagoMfa(false);
          idemPagoRef.current = '';
          setPayError(t('qr_err_mfa'));
        }}
        onVerified={() => {
          setShowPagoMfa(false);
          handleScannedPayment();
        }}
        confirmLabel={t('mfa_verify_and_pay')}
      />

      {/* TOTP para envios de monto alto desde el flujo de escaneo */}
      <MfaChallengeSheet
        isOpen={showEnvioMfa}
        onClose={() => {
          setShowEnvioMfa(false);
          // Sin verificar, el envio no salio: el siguiente es otro intento. Se
          // suelta esa llave, y no otra que siga pendiente.
          soltarIntento(persona, 'sinpe', llaveDelMfa);
        }}
        onVerified={() => {
          setShowEnvioMfa(false);
          handleEnviarAEscaneado();
        }}
        confirmLabel={t('mfa_verify_and_send')}
      />

    </div>
  );
};
