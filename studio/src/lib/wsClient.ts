import type { Step } from '../types/assay';
import { issueWSTicket } from './api';

export type WSConnectionStatus = 'disconnected' | 'connecting' | 'connected' | 'reconnecting' | 'error';

export interface StreamFrameMessage {
  type: 'frame';
  seq: number;
  data?: string;
  url?: string;
}

export interface StudioWSHandlers {
  onStatus?: (status: WSConnectionStatus, detail?: string) => void;
  onFrame?: (frame: StreamFrameMessage) => void;
  onRecordedStep?: (step: Step) => void;
  onAckSent?: (seq: number) => void;
  onReconnectAttempt?: (attempt: number, maxAttempts: number) => void;
  onReconnected?: (attemptsTaken: number) => void;
  onIframeNotice?: (detail: string) => void;
  autoReconnect?: boolean;
  maxReconnectAttempts?: number;
  reconnectBaseDelayMs?: number;
}

export class StudioWSClient {
  private ws: WebSocket | null = null;
  private readonly handlers: StudioWSHandlers;
  private ackCount = 0;
  private wsFactory?: (url: string) => WebSocket;
  private manualClose = false;
  private reconnectAttempt = 0;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;

  constructor(handlers: StudioWSHandlers = {}) {
    this.handlers = handlers;
  }

  get totalAcksSent(): number {
    return this.ackCount;
  }

  get currentReconnectAttempt(): number {
    return this.reconnectAttempt;
  }

  private get maxAttempts(): number {
    return this.handlers.maxReconnectAttempts ?? 5;
  }

  private get baseDelayMs(): number {
    return this.handlers.reconnectBaseDelayMs ?? 500;
  }

  private get shouldAutoReconnect(): boolean {
    return this.handlers.autoReconnect !== false;
  }

  private clearReconnectTimer(): void {
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
  }

  async connect(wsFactory?: (url: string) => WebSocket): Promise<void> {
    if (wsFactory) {
      this.wsFactory = wsFactory;
    }
    this.manualClose = false;
    this.clearReconnectTimer();
    await this.openSocket(false);
  }

  private async openSocket(isReconnect: boolean): Promise<void> {
    if (this.manualClose) return;
    if (!isReconnect) {
      this.handlers.onStatus?.('connecting');
    }

    const { wsUrl } = await issueWSTicket();
    if (this.manualClose) return;

    const protocol = typeof window !== 'undefined' && window.location?.protocol === 'https:' ? 'wss:' : 'ws:';
    const host = typeof window !== 'undefined' && window.location?.host ? window.location.host : '127.0.0.1:4900';
    const targetURL = wsUrl.startsWith('ws') ? wsUrl : `${protocol}//${host}${wsUrl}`;

    const socket = this.wsFactory ? this.wsFactory(targetURL) : new WebSocket(targetURL);
    this.ws = socket;

    socket.onopen = () => {
      const taken = this.reconnectAttempt;
      this.reconnectAttempt = 0;
      this.handlers.onStatus?.('connected');
      if (isReconnect || taken > 0) {
        this.handlers.onReconnected?.(taken);
      }
    };

    socket.onclose = () => {
      if (this.ws === socket) {
        this.ws = null;
      }
      if (this.manualClose) {
        this.handlers.onStatus?.('disconnected');
        return;
      }
      if (this.shouldAutoReconnect && this.reconnectAttempt < this.maxAttempts) {
        this.scheduleReconnect();
        return;
      }
      this.handlers.onStatus?.(
        'error',
        `Stream disconnected after ${this.reconnectAttempt} reconnect attempt(s); recorded steps preserved locally.`,
      );
    };

    socket.onerror = () => {
      if (!this.manualClose && !this.shouldAutoReconnect) {
        this.handlers.onStatus?.('error', 'WebSocket stream error');
      }
    };

    socket.onmessage = (event) => {
      this.handleRawMessage(String(event.data));
    };
  }

  private scheduleReconnect(): void {
    this.clearReconnectTimer();
    this.reconnectAttempt += 1;
    const attempt = this.reconnectAttempt;
    const delayMs = Math.min(this.baseDelayMs * 2 ** (attempt - 1), 8000);
    this.handlers.onStatus?.(
      'reconnecting',
      `Reconnecting stream (attempt ${attempt}/${this.maxAttempts})`,
    );
    this.handlers.onReconnectAttempt?.(attempt, this.maxAttempts);

    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      if (this.manualClose) return;
      void this.openSocket(true).catch(() => {
        if (this.manualClose) return;
        if (this.reconnectAttempt < this.maxAttempts) {
          this.scheduleReconnect();
        } else {
          this.handlers.onStatus?.(
            'error',
            `Unable to reconnect stream after ${this.maxAttempts} attempts; recorded steps preserved locally.`,
          );
        }
      });
    }, delayMs);
  }

  handleRawMessage(raw: string): void {
    let msg: Record<string, unknown>;
    try {
      msg = JSON.parse(raw) as Record<string, unknown>;
    } catch {
      return;
    }

    if (msg.type === 'frame' || typeof msg.seq === 'number') {
      const seq = Number(msg.seq ?? 0);
      if (seq > 0) {
        this.sendAck(seq);
      }
      if (msg.type === 'frame') {
        this.handlers.onFrame?.({
          type: 'frame',
          seq,
          data: typeof msg.data === 'string' ? msg.data : undefined,
          url: typeof msg.url === 'string' ? msg.url : undefined,
        });
      }
      return;
    }

    if (msg.type === 'recorded_step' && msg.step && typeof msg.step === 'object') {
      this.handlers.onRecordedStep?.(msg.step as Step);
      return;
    }

    if (msg.type === 'iframe_notice' || msg.type === 'cross_origin_iframe') {
      const detail =
        typeof msg.detail === 'string'
          ? msg.detail
          : typeof msg.message === 'string'
            ? msg.message
            : 'Detected cross-origin iframe surface that blocks out-of-band accessibility inspection.';
      this.handlers.onIframeNotice?.(detail);
      return;
    }

    if (msg.type === 'proxy_error' || typeof msg.warning === 'string' || typeof msg.error === 'string') {
      const text = [msg.errorCode, msg.error, msg.warning].filter((v) => typeof v === 'string' && v).join(': ');
      if (/cross[- ]?origin|iframe/i.test(text)) {
        this.handlers.onIframeNotice?.(text);
      } else if (msg.type === 'proxy_error' && text) {
        this.handlers.onStatus?.('error', text);
      }
    }
  }

  sendAck(seq: number): void {
    if (!this.ws || this.ws.readyState !== 1) {
      return;
    }
    this.ackCount += 1;
    this.ws.send(JSON.stringify({ type: 'ack', pacing: 'ack', seq }));
    this.handlers.onAckSent?.(seq);
  }

  sendInput(event: {
    action: 'click' | 'dblclick' | 'fill' | 'type' | 'press' | 'open';
    x?: number;
    y?: number;
    ref?: string;
    text?: string;
    key?: string;
    url?: string;
  }): boolean {
    if (!this.ws || this.ws.readyState !== 1) {
      return false;
    }
    this.ws.send(JSON.stringify({ type: event.action, ...event }));
    return true;
  }

  close(): void {
    this.manualClose = true;
    this.clearReconnectTimer();
    this.reconnectAttempt = 0;
    if (this.ws) {
      const sock = this.ws;
      this.ws = null;
      sock.close();
    }
    this.handlers.onStatus?.('disconnected');
  }
}
