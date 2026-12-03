import type { Step } from '../types/assay';
import { issueWSTicket } from './api';

export interface StreamFrameMessage {
  type: 'frame';
  seq: number;
  data?: string;
  url?: string;
}

export interface StudioWSHandlers {
  onStatus?: (status: 'connecting' | 'connected' | 'closed' | 'error', detail?: string) => void;
  onFrame?: (frame: StreamFrameMessage) => void;
  onRecordedStep?: (step: Step) => void;
  onAckSent?: (seq: number) => void;
}

export class StudioWSClient {
  private ws: WebSocket | null = null;
  private readonly handlers: StudioWSHandlers;
  private ackCount = 0;

  constructor(handlers: StudioWSHandlers = {}) {
    this.handlers = handlers;
  }

  get totalAcksSent(): number {
    return this.ackCount;
  }

  async connect(wsFactory?: (url: string) => WebSocket): Promise<void> {
    this.handlers.onStatus?.('connecting');
    const { wsUrl } = await issueWSTicket();
    const targetURL = wsUrl.startsWith('ws')
      ? wsUrl
      : `${window.location.protocol === 'https:' ? 'wss:' : 'ws:'}//${window.location.host}${wsUrl}`;

    const socket = wsFactory ? wsFactory(targetURL) : new WebSocket(targetURL);
    this.ws = socket;

    socket.onopen = () => {
      this.handlers.onStatus?.('connected');
    };
    socket.onclose = () => {
      this.handlers.onStatus?.('closed');
    };
    socket.onerror = () => {
      this.handlers.onStatus?.('error', 'WebSocket stream error');
    };
    socket.onmessage = (event) => {
      this.handleRawMessage(String(event.data));
    };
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
    if (this.ws) {
      this.ws.close();
      this.ws = null;
    }
  }
}
