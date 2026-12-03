import {NotificationType} from 'argo-ui/src/components/notifications/notifications';
import * as React from 'react';
import {useContext, useMemo} from 'react';

import {Context} from '../../../shared/context';
import {isArchivedWorkflow, isWorkflowInCluster, Workflow} from '../../../shared/models';
import {services} from '../../../shared/services';
import * as Actions from '../../../shared/workflow-operations-map';
import {WorkflowOperation, WorkflowOperationAction, WorkflowOperationName} from '../../../shared/workflow-operations-map';

import './workflows-toolbar.scss';

interface WorkflowsToolbarProps {
    selectedWorkflows: Map<string, Workflow>;
    disabledActions: Actions.OperationDisabled;
    clearSelection: () => void;
    loadWorkflows: () => void;
}

interface WorkflowsOperation extends WorkflowOperation {
    isDisabled: boolean;
    action: () => Promise<any>;
}

export function WorkflowsToolbar(props: WorkflowsToolbarProps) {
    const {popup, notifications} = useContext(Context);
    const numberSelected = props.selectedWorkflows.size;

    const operations = useMemo<WorkflowsOperation[]>(() => {
        const actions: any = Actions.WorkflowOperationsMap;

        return Object.keys(actions).map((actionName: WorkflowOperationName) => {
            const action = actions[actionName];
            return {
                title: action.title,
                iconClassName: action.iconClassName,
                isDisabled: props.disabledActions[actionName],
                action: async () => {
                    const confirmed = await popup.confirm('Confirm', `Are you sure you want to ${action.title.toLowerCase()} all selected workflows?`);
                    if (!confirmed) {
                        return;
                    }

                    let deleteArchived = false;
                    if (action.title === 'DELETE') {
                        // check if there are archived workflows to delete
                        for (const entry of props.selectedWorkflows) {
                            if (isArchivedWorkflow(entry[1])) {
                                deleteArchived = await popup.confirm('Confirm', 'Do you also want to delete them from the Archived Workflows database?');
                                break;
                            }
                        }
                    }

                    await performActionOnSelectedWorkflows(action.title, action.action, deleteArchived);

                    props.clearSelection();
                    notifications.show({
                        content: `Performed '${action.title}' on selected workflows.`,
                        type: NotificationType.Success
                    });
                    props.loadWorkflows();
                },
                disabled: () => false
            } as WorkflowsOperation;
        });
    }, [props.selectedWorkflows]);

    async function performActionOnSelectedWorkflows(title: string, action: WorkflowOperationAction, deleteArchived: boolean): Promise<any> {
        const promises: Promise<any>[] = [];
        props.selectedWorkflows.forEach((wf: Workflow) => {
            if (title === 'DELETE') {
                promises.push(deleteWorkflow(wf, deleteArchived));
            } else {
                promises.push(
                    action(wf).catch(reason => {
                        notifications.show({
                            content: `Unable to ${title} workflow: ${reason.content.toString()}`,
                            type: NotificationType.Error
                        });
                    })
                );
            }
        });
        return Promise.all(promises);
    }

    async function deleteWorkflow(wf: Workflow, deleteArchived: boolean): Promise<any> {
        const promises: Promise<any>[] = [];
        if (await isStillInCluster(wf)) {
            promises.push(
                services.workflows.delete(wf.metadata.name, wf.metadata.namespace).catch(reason =>
                    notifications.show({
                        content: `Unable to delete workflow ${wf.metadata.name} in the cluster: ${reason.toString()}`,
                        type: NotificationType.Error
                    })
                )
            );
        }
        if (deleteArchived && isArchivedWorkflow(wf)) {
            promises.push(
                services.workflows.deleteArchived(wf.metadata.uid, wf.metadata.namespace).catch(reason =>
                    notifications.show({
                        content: `Unable to delete workflow ${wf.metadata.name} in database: ${reason.toString()}`,
                        type: NotificationType.Error
                    })
                )
            );
        }
        return Promise.all(promises);
    }

    async function isStillInCluster(wf: Workflow): Promise<boolean> {
        if (isWorkflowInCluster(wf)) {
            return true;
        }
        // The list API returns archived workflows from the archive database, labelled 'Persisted', even when
        // they still exist in the cluster. Getting by UID returns the cluster copy only if it is the same workflow.
        try {
            const current = await services.workflows.get(wf.metadata.namespace, wf.metadata.name, wf.metadata.uid);
            return isWorkflowInCluster(current);
        } catch (reason) {
            notifications.show({
                content: `Unable to check if workflow ${wf.metadata.name} is in the cluster: ${reason.toString()}`,
                type: NotificationType.Error
            });
            return false;
        }
    }

    return (
        <div className={`workflows-toolbar ${numberSelected === 0 ? 'hidden' : ''}`}>
            <div className='workflows-toolbar__count'>
                {numberSelected === 0 ? 'No' : numberSelected}
                &nbsp;workflow{numberSelected === 1 ? '' : 's'} selected
            </div>
            <div className='workflows-toolbar__actions'>
                {operations.map(operation => {
                    return (
                        <button
                            key={operation.title}
                            onClick={operation.action}
                            className={`workflows-toolbar__actions--${operation.title} workflows-toolbar__actions--action`}
                            disabled={numberSelected === 0 || operation.isDisabled}>
                            <i className={operation.iconClassName} />
                            &nbsp;{operation.title}
                        </button>
                    );
                })}
            </div>
        </div>
    );
}
