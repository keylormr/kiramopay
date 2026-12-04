import { useEffect, useRef, useCallback } from 'react';
import { App } from '@capacitor/app';
import { Capacitor } from '@capacitor/core';
import { useAuthStore } from '@/stores/auth.store';
import { useNotificationStore } from '@/stores/notification.store';
import { refreshNotifications } from '@/services/dataSync';
import type { Notification } from '@/types';
import { resolveWsBaseUrl } from '@/api/baseUrl';

// Un aviso que el servidor manda mientras el socket esta caido se pierde: el
// servidor lo guarda y lo reparte una sola vez por los sockets abiertos. Con la
// pantalla apagada o la app en segundo plano el socket muere seguido, asi que
// la campana vuelve a pedir la lista al reconectar y al volver la app al
// frente. Este minimo evita pedirla dos veces por el mismo regreso (la
// visibilidad y el evento nativo llegan juntos).
export const MINIMO_ENTRE_RECARGAS_MS = 10_000;

interface NotificationWsMessage {
  type: 'notification' | 'auth_ok' | 'auth_error';
  notification?: Notification;
  message?: string;
}

interface UseNotificationsWsOptions {
  enabled?: boolean;
  reconnectInterval?: number;
  /** Espera tras un auth_error, mas larga que la normal. Ver authFailedRef. */
  authErrorInterval?: number;
}

export function useNotificationsWs(options: UseNotificationsWsOptions = {}) {
  const { enabled = true, reconnectInterval = 5000, authErrorInterval = 30000 } = options;
  const wsRef = useRef<WebSocket | null>(null);
  const reconnectTimerRef = useRef<number | null>(null);
  // El servidor rechazo el token de este socket. Pasa cuando la sesion se
  // revoco en otro lado: al bloquear la cuenta, el servidor cierra la conexion
  // abierta y el token en memoria ya no vale. Sin esta marca, el hook
  // reintentaba cada 5 s con el mismo token muerto y dejaba el socket abierto
  // sin identidad, porque auth_error no cerraba nada.
  const authFailedRef = useRef(false);
  const connectRef = useRef<() => void>(() => {});
  // La primera conexion no recarga: la lista ya se pidio al entrar
  // (syncAllData). Las siguientes si, porque pudo llegar algo mientras tanto.
  const yaAutenticoRef = useRef(false);
  const ultimaRecargaRef = useRef(0);
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const addNotification = useNotificationStore((s) => s.addNotification);

  // `siempre`: la reconexion recarga aunque se haya recargado hace poco. Al
  // volver al frente el socket viejo puede seguir vivo un rato sin servir, y
  // un aviso de ese rato solo aparece si la reconexion que sigue pide la lista.
  const recargarLista = useCallback((siempre = false) => {
    const ahora = Date.now();
    if (!siempre && ahora - ultimaRecargaRef.current < MINIMO_ENTRE_RECARGAS_MS) return;
    ultimaRecargaRef.current = ahora;
    void refreshNotifications().catch(() => {});
  }, []);

  const connect = useCallback(() => {
    const wsBase = resolveWsBaseUrl();
    if (!wsBase || !enabled || !isAuthenticated) return;

    const wsUrl = wsBase + '/ws/notifications';

    try {
      const ws = new WebSocket(wsUrl);
      wsRef.current = ws;

      ws.onopen = () => {
        authFailedRef.current = false;
        // Authenticate with the in-memory access token (tokens are no longer
        // kept in localStorage). Without a token the server keeps the socket
        // unauthenticated and sends nothing user-specific.
        const token = useAuthStore.getState().accessToken;
        if (token) {
          ws.send(JSON.stringify({ type: 'auth', token }));
        }

        if (reconnectTimerRef.current) {
          clearTimeout(reconnectTimerRef.current);
          reconnectTimerRef.current = null;
        }
      };

      ws.onmessage = (event) => {
        try {
          const data: NotificationWsMessage = JSON.parse(event.data);

          if (data.type === 'notification' && data.notification) {
            addNotification(data.notification);
          } else if (data.type === 'auth_ok') {
            if (yaAutenticoRef.current) recargarLista(true);
            yaAutenticoRef.current = true;
          } else if (data.type === 'auth_error') {
            // Un socket rechazado no sirve para nada y el servidor no lo cierra:
            // se cierra aqui y el siguiente intento espera mas. Sigue
            // reintentando porque el caso benigno (el token de acceso vencio y
            // se renovara) tiene que curarse solo.
            authFailedRef.current = true;
            ws.close();
          }
        } catch {
          // Ignore malformed messages
        }
      };

      ws.onclose = () => {
        wsRef.current = null;
        const espera = authFailedRef.current ? authErrorInterval : reconnectInterval;
        authFailedRef.current = false;
        if (enabled && isAuthenticated) {
          reconnectTimerRef.current = window.setTimeout(() => connectRef.current(), espera);
        }
      };

      ws.onerror = () => {
        ws.close();
      };
    } catch {
      // WebSocket creation failed
    }
  }, [enabled, isAuthenticated, reconnectInterval, authErrorInterval, addNotification, recargarLista]);

  useEffect(() => {
    connectRef.current = connect;
  }, [connect]);

  useEffect(() => {
    if (isAuthenticated && enabled) {
      connect();
    }

    return () => {
      if (wsRef.current) {
        wsRef.current.close();
        wsRef.current = null;
      }
      if (reconnectTimerRef.current) {
        clearTimeout(reconnectTimerRef.current);
        reconnectTimerRef.current = null;
      }
    };
  }, [connect, isAuthenticated, enabled]);

  // Al volver la app al frente: recargar la lista y, si el socket murio
  // mientras no se veia, reconectar ya en vez de esperar el reintento.
  useEffect(() => {
    if (!enabled || !isAuthenticated) return;

    const alVolver = () => {
      recargarLista();
      if (!wsRef.current) {
        if (reconnectTimerRef.current) {
          clearTimeout(reconnectTimerRef.current);
          reconnectTimerRef.current = null;
        }
        connectRef.current();
      }
    };
    const alCambiarVisibilidad = () => {
      if (document.visibilityState === 'visible') alVolver();
    };
    document.addEventListener('visibilitychange', alCambiarVisibilidad);

    // En el telefono, ademas, el evento de la app: no depender solo de que el
    // WebView avise su visibilidad.
    const escucha = Capacitor.isNativePlatform()
      ? App.addListener('appStateChange', ({ isActive }) => {
          if (isActive) alVolver();
        })
      : null;

    return () => {
      document.removeEventListener('visibilitychange', alCambiarVisibilidad);
      void escucha?.then((manejador) => manejador.remove()).catch(() => undefined);
    };
  }, [enabled, isAuthenticated, recargarLista]);
}
