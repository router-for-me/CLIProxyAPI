import { authFilesApi } from '@/services/api';
import type { AuthFileItem } from '@/types';
import { createResource } from './resource';

export const useCredentials = createResource<AuthFileItem[]>(async () => (await authFilesApi.list()).files);
