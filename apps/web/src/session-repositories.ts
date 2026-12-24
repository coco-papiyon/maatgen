import type { InjectionKey, Ref } from 'vue';

export interface SessionRepository {
  nodeId: string;
  nodeName: string;
  workspace: string;
}

export const sessionRepositoryFilterKey: InjectionKey<{
  selection: Ref<SessionRepository | null>;
  options: Ref<SessionRepository[]>;
}> = Symbol('sessionRepositoryFilter');
