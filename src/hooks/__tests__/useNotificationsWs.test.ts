import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { renderHook, act } from '@testing-library/react';
import { useNotificationsWs } from '../useNotificationsWs';

// Mock stores
const mockAddNotification = vi.fn();
let mockIsAuthenticated = true;
let mockAccessToken: string | null = 'test-jwt-token';

vi.mock('@/stores/auth.store', () => {
  const useAuthStore = (selector: (s: { isAuthenticated: boolean }) => boolean) =>
    selector({ isAuthenticated: mockIsAuthenticated });
  useAuthStore.getState = () => ({ accessToken: mockAccessToken });
  return { useAuthStore };
});

vi.mock('@/stores/notification.store', () => ({
  useNotificationStore: (selector: (s: { addNotification: typeof mockAddNotification }) => typeof mockAddNotification) =>
    selector({ addNotification: mockAddNotification }),
}));

const mockRefreshNotifications = vi.fn(() => Promise.resolve());
vi.mock('@/services/dataSync', () => ({
  refreshNotifications: () => mockRefreshNotifications(),
}));

function ponerVisibilidad(estado: 'visible' | 'hidden') {
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => estado });
  document.dispatchEvent(new Event('visibilitychange'));
}

// Mock WebSocket
class MockWebSocket {
  static instances: MockWebSocket[] = [];
  url: string;
  onopen: (() => void) | null = null;
  onclose: (() => void) | null = null;
  onmessage: ((event: { data: string }) => void) | null = null;
  onerror: (() => void) | null = null;
  send = vi.fn();
  close = vi.fn(() => {
    this.onclose?.();
  });

  constructor(url: string) {
    this.url = url;
    MockWebSocket.instances.push(this);
  }

  simulateOpen() {
    this.onopen?.();
  }

  simulateMessage(data: unknown) {
    this.onmessage?.({ data: JSON.stringify(data) });
  }
}

describe('useNotificationsWs', () => {
  const originalEnv = import.meta.env.VITE_API_URL;

  beforeEach(() => {
    vi.stubGlobal('WebSocket', MockWebSocket);
    MockWebSocket.instances = [];
    mockAddNotification.mockClear();
    mockRefreshNotifications.mockClear();
    mockIsAuthenticated = true;
    mockAccessToken = 'test-jwt-token';
    // Set API URL for tests
    import.meta.env.VITE_API_URL = 'http://localhost:8080';
  });

  afterEach(() => {
    import.meta.env.VITE_API_URL = originalEnv;
    vi.restoreAllMocks();
  });

  it('connects to /ws/notifications when authenticated', () => {
    renderHook(() => useNotificationsWs());

    expect(MockWebSocket.instances).toHaveLength(1);
    expect(MockWebSocket.instances[0].url).toBe('ws://localhost:8080/ws/notifications');
  });

  it('sends auth message with token on open', () => {
    renderHook(() => useNotificationsWs());

    const ws = MockWebSocket.instances[0];
    act(() => ws.simulateOpen());

    expect(ws.send).toHaveBeenCalledWith(
      JSON.stringify({ type: 'auth', token: 'test-jwt-token' })
    );
  });

  it('adds notification to store when received', () => {
    renderHook(() => useNotificationsWs());

    const ws = MockWebSocket.instances[0];
    act(() => ws.simulateOpen());
    act(() =>
      ws.simulateMessage({
        type: 'notification',
        notification: {
          id: 'n1',
          title: 'Transfer received',
          message: 'You received 5000 CRC',
          type: 'transaction',
          date: '2026-02-16',
          read: false,
        },
      })
    );

    expect(mockAddNotification).toHaveBeenCalledWith({
      id: 'n1',
      title: 'Transfer received',
      message: 'You received 5000 CRC',
      type: 'transaction',
      date: '2026-02-16',
      read: false,
    });
  });

  it('does not connect when not authenticated', () => {
    mockIsAuthenticated = false;
    renderHook(() => useNotificationsWs());

    expect(MockWebSocket.instances).toHaveLength(0);
  });

  it('does not connect when disabled', () => {
    renderHook(() => useNotificationsWs({ enabled: false }));

    expect(MockWebSocket.instances).toHaveLength(0);
  });

  it('does not connect when VITE_API_URL is empty', () => {
    import.meta.env.VITE_API_URL = '';
    renderHook(() => useNotificationsWs());

    expect(MockWebSocket.instances).toHaveLength(0);
  });

  it('ignores malformed messages', () => {
    renderHook(() => useNotificationsWs());

    const ws = MockWebSocket.instances[0];
    act(() => ws.simulateOpen());

    // Send a non-notification message - should not crash
    act(() =>
      ws.simulateMessage({ type: 'auth_ok', message: 'Authenticated' })
    );

    expect(mockAddNotification).not.toHaveBeenCalled();
  });

  it('closes the socket on auth_error and waits longer before retrying', () => {
    vi.useFakeTimers();
    try {
      renderHook(() => useNotificationsWs({ reconnectInterval: 5000, authErrorInterval: 30000 }));

      const ws = MockWebSocket.instances[0];
      act(() => ws.simulateOpen());

      // El servidor rechaza el token: pasa al bloquear la cuenta, cuando el
      // token en memoria ya quedo revocado y el socket abierto se corto.
      act(() => ws.simulateMessage({ type: 'auth_error' }));
      expect(ws.close).toHaveBeenCalled();

      // A los 5 s (la espera normal) todavia no reintenta.
      act(() => { vi.advanceTimersByTime(5000); });
      expect(MockWebSocket.instances).toHaveLength(1);

      // A los 30 s si: el caso benigno (token vencido que se renovara) tiene
      // que curarse solo, asi que la espera es mas larga, no infinita.
      act(() => { vi.advanceTimersByTime(25000); });
      expect(MockWebSocket.instances).toHaveLength(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it('no recarga la lista en la primera conexion, si al reconectar', () => {
    vi.useFakeTimers();
    try {
      renderHook(() => useNotificationsWs({ reconnectInterval: 5000 }));

      const primero = MockWebSocket.instances[0];
      act(() => primero.simulateOpen());
      act(() => primero.simulateMessage({ type: 'auth_ok' }));
      // La lista ya se pidio al entrar: la primera conexion no la repite.
      expect(mockRefreshNotifications).not.toHaveBeenCalled();

      // El socket se cae (pantalla apagada) y un aviso enviado en ese rato se
      // pierde: al volver a conectar se pide la lista otra vez.
      act(() => primero.close());
      act(() => { vi.advanceTimersByTime(5000); });
      const segundo = MockWebSocket.instances[1];
      act(() => segundo.simulateOpen());
      act(() => segundo.simulateMessage({ type: 'auth_ok' }));
      expect(mockRefreshNotifications).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('recarga la lista al volver al frente, una vez por regreso', () => {
    vi.useFakeTimers();
    try {
      renderHook(() => useNotificationsWs());
      act(() => MockWebSocket.instances[0].simulateOpen());

      act(() => ponerVisibilidad('hidden'));
      expect(mockRefreshNotifications).not.toHaveBeenCalled();

      act(() => ponerVisibilidad('visible'));
      act(() => ponerVisibilidad('visible'));
      expect(mockRefreshNotifications).toHaveBeenCalledTimes(1);

      act(() => { vi.advanceTimersByTime(10_000); });
      act(() => ponerVisibilidad('visible'));
      expect(mockRefreshNotifications).toHaveBeenCalledTimes(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it('la reconexion recarga aunque se acabe de recargar al volver al frente', () => {
    vi.useFakeTimers();
    try {
      renderHook(() => useNotificationsWs({ reconnectInterval: 5000 }));
      const primero = MockWebSocket.instances[0];
      act(() => primero.simulateOpen());
      act(() => primero.simulateMessage({ type: 'auth_ok' }));

      // Vuelve al frente con el socket viejo todavia abierto: recarga una vez.
      act(() => ponerVisibilidad('visible'));
      expect(mockRefreshNotifications).toHaveBeenCalledTimes(1);

      // Ese socket muere a los pocos segundos. Lo que el servidor le mando en
      // ese rato se perdio, asi que la reconexion vuelve a pedir la lista.
      act(() => primero.close());
      act(() => { vi.advanceTimersByTime(5000); });
      const segundo = MockWebSocket.instances[1];
      act(() => segundo.simulateOpen());
      act(() => segundo.simulateMessage({ type: 'auth_ok' }));
      expect(mockRefreshNotifications).toHaveBeenCalledTimes(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it('al volver al frente con el socket caido reconecta sin esperar el reintento', () => {
    vi.useFakeTimers();
    try {
      renderHook(() => useNotificationsWs({ reconnectInterval: 5000 }));
      act(() => MockWebSocket.instances[0].close());
      expect(MockWebSocket.instances).toHaveLength(1);

      act(() => ponerVisibilidad('visible'));
      expect(MockWebSocket.instances).toHaveLength(2);

      // El reintento pendiente se cancelo: no abre un tercer socket.
      act(() => { vi.advanceTimersByTime(5000); });
      expect(MockWebSocket.instances).toHaveLength(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it('cleans up WebSocket on unmount', () => {
    const { unmount } = renderHook(() => useNotificationsWs());

    const ws = MockWebSocket.instances[0];
    unmount();

    expect(ws.close).toHaveBeenCalled();
  });
});
