/**
 * @jest-environment jsdom
 */
import {firstValueFrom, of} from 'rxjs';

import {Workflow} from '../models';
import requests from './requests';
import {WorkflowsService} from './workflows-service';

jest.mock('./requests');

const workflow = (name: string, namespace: string, uid: string): Workflow => {
    return {
        metadata: {
            name,
            namespace,
            uid
        },
        spec: {}
    };
};

describe('workflow service', () => {
    const service = WorkflowsService;

    afterEach(() => jest.restoreAllMocks());

    test('delete keeps the existing URL when no UID was supplied', async () => {
        const request = jest.spyOn(requests, 'delete').mockImplementation(() => Promise.resolve({body: {}}) as any);
        await service.delete('hello-world', 'argo');
        expect(request.mock.calls).toEqual([['api/v1/workflows/argo/hello-world']]);
    });

    test('getArtifactLogsUrl', () => {
        expect(service.getArtifactLogsPath(workflow('hello-world', 'argo', 'test-uid'), 'test-node', 'test-container', false)).toBe(
            'artifact-files/argo/workflows/hello-world/test-node/outputs/test-container-logs'
        );
        expect(service.getArtifactLogsPath(workflow('hello-world', 'argo', 'test-uid'), 'test-node', 'test-container', true)).toBe(
            'artifact-files/argo/archived-workflows/test-uid/test-node/outputs/test-container-logs'
        );
    });

    test('getArtifactDownloadUrl', () => {
        expect(service.getArtifactDownloadUrl(workflow('hello-world', 'argo', 'test-uid'), 'test-node', 'test-artifact', false, false)).toBe(
            '/artifact-files/argo/workflows/hello-world/test-node/outputs/test-artifact'
        );
        expect(service.getArtifactDownloadUrl(workflow('hello-world', 'argo', 'test-uid'), 'test-node', 'test-artifact', true, false)).toBe(
            '/artifact-files/argo/archived-workflows/test-uid/test-node/outputs/test-artifact'
        );
        expect(service.getArtifactDownloadUrl(workflow('hello-world', 'argo', 'test-uid'), 'test-node', 'test-artifact', false, true)).toBe(
            '/artifact-files/argo/workflows/hello-world/test-node/inputs/test-artifact'
        );
        expect(service.getArtifactDownloadUrl(workflow('hello-world', 'argo', 'test-uid'), 'test-node', 'test-artifact', true, true)).toBe(
            '/artifact-files/argo/archived-workflows/test-uid/test-node/inputs/test-artifact'
        );
    });

    test('getContainerLogs for completed container set', async () => {
        const completedWorkflow = {
            ...workflow('test-workflow-1', 'argo', 'test-uid'),
            spec: {
                templates: [
                    {
                        name: 'container-set',
                        containerSet: {containers: [{name: 'step-1'}]}
                    }
                ]
            },
            status: {
                nodes: {
                    'test-node': {
                        id: 'test-node',
                        phase: 'Succeeded',
                        templateName: 'container-set',
                        outputs: {artifacts: [{name: 'step-1-logs'}]}
                    }
                }
            }
        } as unknown as Workflow;
        const requestedWorkflow = workflow('hello-world', 'argo', 'test-uid');
        jest.spyOn(service, 'get').mockResolvedValue(completedWorkflow);
        const getArtifactLogs = jest.spyOn(service, 'getContainerLogsFromArtifact').mockReturnValue(of({content: 'from artifact', podName: 'test-pod'}));
        const getClusterLogs = jest.spyOn(service, 'getContainerLogsFromCluster').mockReturnValue(of({content: 'from cluster', podName: 'test-pod'}));

        const log = await firstValueFrom(service.getContainerLogs(requestedWorkflow, 'test-pod', 'test-node', 'step-1', '', false));

        expect(log.content).toBe('from artifact');
        expect(service.get).toHaveBeenCalledWith('argo', 'hello-world');
        expect(getArtifactLogs).toHaveBeenCalledWith(completedWorkflow, 'test-node', 'step-1', '', false);
        expect(getClusterLogs).not.toHaveBeenCalled();
    });

    test('getContainerLogs for completed main container', async () => {
        const completedWorkflow = {
            ...workflow('test-workflow-1', 'argo', 'test-uid'),
            spec: {templates: [{name: 'normal-container'}]},
            status: {
                nodes: {
                    'test-node': {
                        id: 'test-node',
                        phase: 'Succeeded',
                        templateName: 'normal-container',
                        outputs: {artifacts: [{name: 'main-logs'}]}
                    }
                }
            }
        } as unknown as Workflow;
        jest.spyOn(service, 'get').mockResolvedValue(completedWorkflow);
        const getArtifactLogs = jest.spyOn(service, 'getContainerLogsFromArtifact').mockReturnValue(of({content: 'from artifact', podName: 'test-pod'}));
        const getClusterLogs = jest.spyOn(service, 'getContainerLogsFromCluster').mockReturnValue(of({content: 'from cluster', podName: 'test-pod'}));

        const log = await firstValueFrom(service.getContainerLogs(workflow('test-workflow-1', 'argo', 'test-uid'), 'test-pod', 'test-node', 'main', '', false));

        expect(log.content).toBe('from artifact');
        expect(getArtifactLogs).toHaveBeenCalledWith(completedWorkflow, 'test-node', 'main', '', false);
        expect(getClusterLogs).not.toHaveBeenCalled();
    });

    test('getContainerLogs for a container not in the node', async () => {
        const completedWorkflow = {
            ...workflow('test-workflow-1', 'argo', 'test-uid'),
            spec: {templates: [{name: 'normal-container'}]},
            status: {
                nodes: {
                    'test-node': {
                        id: 'test-node',
                        phase: 'Succeeded',
                        templateName: 'normal-container',
                        outputs: {artifacts: [{name: 'some-other-step-logs'}]}
                    }
                }
            }
        } as unknown as Workflow;
        jest.spyOn(service, 'get').mockResolvedValue(completedWorkflow);
        const getArtifactLogs = jest.spyOn(service, 'getContainerLogsFromArtifact').mockReturnValue(of({content: 'from artifact', podName: 'test-pod'}));
        const getClusterLogs = jest.spyOn(service, 'getContainerLogsFromCluster').mockReturnValue(of({content: 'from cluster', podName: 'test-pod'}));

        const log = await firstValueFrom(service.getContainerLogs(completedWorkflow, 'test-pod', 'test-node', 'missing-container', '', false));

        expect(log.content).toBe('from cluster');
        expect(getArtifactLogs).not.toHaveBeenCalled();
        expect(getClusterLogs).toHaveBeenCalledWith(completedWorkflow, 'test-pod', 'missing-container', '');
    });

    test('getContainerLogs for a container in inline template', async () => {
        const completedWorkflow = {
            ...workflow('test-workflow-1', 'argo', 'test-uid'),
            spec: {
                templates: [
                    {
                        name: 'inline-template',
                        dag: {
                            tasks: [
                                {
                                    name: 'some-template',
                                    inline: {
                                        containerSet: {
                                            containers: [
                                                {
                                                    name: 'step-1'
                                                },
                                                {
                                                    name: 'step-2'
                                                }
                                            ]
                                        }
                                    }
                                }
                            ]
                        }
                    }
                ]
            },
            status: {
                nodes: {
                    'test-node': {
                        id: 'test-node',
                        phase: 'Succeeded',
                        type: 'Pod',
                        templateName: '',
                        outputs: {artifacts: [{name: 'step-1-logs'}, {name: 'step-2-logs'}]}
                    }
                }
            }
        } as unknown as Workflow;
        jest.spyOn(service, 'get').mockResolvedValue(completedWorkflow);
        const getArtifactLogs = jest.spyOn(service, 'getContainerLogsFromArtifact').mockReturnValue(of({content: 'from artifact', podName: 'test-pod'}));
        const getClusterLogs = jest.spyOn(service, 'getContainerLogsFromCluster').mockReturnValue(of({content: 'from cluster', podName: 'test-pod'}));

        const log = await firstValueFrom(service.getContainerLogs(completedWorkflow, 'test-pod', 'test-node', 'step-1', '', false));

        expect(log.content).toBe('from artifact');
        expect(getArtifactLogs).toHaveBeenCalledWith(completedWorkflow, 'test-node', 'step-1', '', false);
        expect(getClusterLogs).not.toHaveBeenCalled();
    });

    test('getContainerLogs for a pooled node', async () => {
        const runningWorkflow = {
            ...workflow('test-workflow-1', 'argo', 'test-uid'),
            spec: {templates: [{name: 'pooled-container', pool: {}}]},
            status: {
                nodes: {
                    'test-node': {
                        id: 'test-node',
                        phase: 'Running',
                        type: 'Pod',
                        templateName: 'pooled-container',
                        pooledTask: {
                            conditions: [{type: 'Claimed', status: 'True', reason: 'Claimed', lastTransitionTime: ''}],
                            taskName: 'test-workflow-1-pooled-container-1',
                            workerPodName: 'pool-0123456789-abcde'
                        }
                    }
                }
            }
        } as unknown as Workflow;
        jest.spyOn(service, 'get').mockResolvedValue(runningWorkflow);
        const getArtifactLogs = jest.spyOn(service, 'getContainerLogsFromArtifact').mockReturnValue(of({content: 'from artifact', podName: 'test-pod'}));
        const getClusterLogs = jest.spyOn(service, 'getContainerLogsFromCluster').mockReturnValue(of({content: 'from cluster', podName: 'test-pod'}));

        // a running pooled node has no logs yet, and calls neither source
        await expect(firstValueFrom(service.getContainerLogs(runningWorkflow, 'test-workflow-1-pooled-container-1', 'test-node', 'main', '', false))).rejects.toThrow(
            'A pooled task has no live logs; its logs are archived when it finishes, if log archiving is enabled'
        );
        expect(getArtifactLogs).not.toHaveBeenCalled();
        expect(getClusterLogs).not.toHaveBeenCalled();

        // once it has finished with main's logs archived, its archived logs, and only main's
        const finishedNode = {...runningWorkflow.status.nodes['test-node'], phase: 'Succeeded', outputs: {artifacts: [{name: 'main-logs'}]}};
        const finishedWorkflow = {...runningWorkflow, status: {nodes: {'test-node': finishedNode}}} as unknown as Workflow;
        jest.spyOn(service, 'get').mockResolvedValue(finishedWorkflow);

        const log = await firstValueFrom(service.getContainerLogs(finishedWorkflow, 'test-workflow-1-pooled-container-1', 'test-node', 'main', '', false));

        expect(log.content).toBe('from artifact');
        expect(getArtifactLogs).toHaveBeenCalledWith(finishedWorkflow, 'test-node', 'main', '', false);
        expect(getClusterLogs).not.toHaveBeenCalled();
        await expect(firstValueFrom(service.getContainerLogs(finishedWorkflow, 'test-workflow-1-pooled-container-1', 'test-node', 'wait', '', false))).rejects.toThrow(
            "A pooled task has only main's archived logs, not wait's"
        );
        jest.spyOn(service, 'get').mockResolvedValue(runningWorkflow);

        // with no pod picked, the logs are the whole workflow's, though the viewer opened on the pooled node
        getArtifactLogs.mockClear();
        const allLog = await firstValueFrom(service.getContainerLogs(runningWorkflow, '', 'test-node', 'main', '', false));

        expect(allLog.content).toBe('from cluster');
        expect(getClusterLogs).toHaveBeenCalledWith(runningWorkflow, '', 'main', '');
        expect(getArtifactLogs).not.toHaveBeenCalled();
    });
});
